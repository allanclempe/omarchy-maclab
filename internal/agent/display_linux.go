//go:build linux

package agent

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DisplayStatus queries the GUI user's Hyprland session for DPMS power state
// without blocking if no session is running.
func (l *Linux) DisplayStatus(ctx context.Context) (on bool, ok bool) {
	if l.GUIUser == "" {
		return false, false
	}
	u, env, err := guiEnv(l.GUIUser, 0)
	if err != nil {
		return false, false
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := append([]string{"-u", u.Username, "--", "env"}, append(env, "hyprctl", "monitors", "-j")...)
	out, err := combinedGroup(exec.CommandContext(cctx, "runuser", args...))
	if err != nil {
		return false, false
	}
	return parseHyprMonitorsDPMS(out)
}

// SetDisplayPower toggles DPMS in the GUI user's running Hyprland session
// without changing any Omarchy or Hyprland configuration files.
func (l *Linux) SetDisplayPower(ctx context.Context, on bool) error {
	if l.GUIUser == "" {
		return fmt.Errorf("no gui_user configured for display control")
	}
	u, env, err := guiEnv(l.GUIUser, 0)
	if err != nil {
		return fmt.Errorf("no active Wayland session for %s: %w", l.GUIUser, err)
	}
	if cur, ok := l.DisplayStatus(ctx); ok && cur == on {
		return nil
	}
	runShell := func(script string) error {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		args := append([]string{"-u", u.Username, "--", "env"}, append(env, "sh", "-c", script)...)
		out, err := combinedGroup(exec.CommandContext(cctx, "runuser", args...))
		if err != nil {
			return fmt.Errorf("display %v: %v: %s", on, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if on {
		script := `if command -v omarchy-brightness-display >/dev/null 2>&1; then
  omarchy-brightness-display on
  if command -v omarchy-brightness-keyboard >/dev/null 2>&1; then
    omarchy-brightness-keyboard restore >/dev/null 2>&1 || true
  fi
else
  hyprctl dispatch 'hl.dsp.dpms({ action = "enable" })' >/dev/null 2>&1 || hyprctl dispatch dpms on
fi`
		if err := runShell(script); err != nil {
			return err
		}
		// Wait briefly for DCP/DPMS scanout to come back before GUI tests or
		// screenshots capture frames; fall back once to legacy `dpms on`.
		deadline := time.Now().Add(3 * time.Second)
		fallbackTried := false
		for time.Now().Before(deadline) {
			if cur, ok := l.DisplayStatus(ctx); ok && cur {
				return nil
			}
			if !fallbackTried && time.Until(deadline) < 2700*time.Millisecond {
				fallbackTried = true
				_ = runShell(`hyprctl dispatch dpms on >/dev/null 2>&1 || true`)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		return nil
	}
	script := `if command -v omarchy-brightness-display >/dev/null 2>&1; then
  omarchy-brightness-display off
  if command -v omarchy-brightness-keyboard >/dev/null 2>&1; then
    omarchy-brightness-keyboard off >/dev/null 2>&1 || true
  fi
else
  hyprctl dispatch 'hl.dsp.dpms({ action = "disable" })' >/dev/null 2>&1 || hyprctl dispatch dpms off
fi`
	if err := runShell(script); err != nil {
		return err
	}
	// omarchy-brightness-display exits 0 even if hl.dsp.dpms is unsupported on
	// an older Hyprland; fall back once to legacy `dpms off` if still lit.
	if cur, ok := l.DisplayStatus(ctx); ok && cur {
		_ = runShell(`hyprctl dispatch dpms off >/dev/null 2>&1 || true`)
	}
	return nil
}

// eviocgbit builds the Linux EVIOCGBIT(ev, size) ioctl request number.
func eviocgbit(ev, size uintptr) uintptr {
	const (
		iocRead = 2
		evType  = 'E'
	)
	return (iocRead << 30) | (size << 16) | (evType << 8) | (0x20 + ev)
}

func readEvBits(fd int, ev uintptr, buf []byte) bool {
	if len(buf) == 0 {
		return false
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), eviocgbit(ev, uintptr(len(buf))), uintptr(unsafe.Pointer(&buf[0])))
	return errno == 0
}

func openHumanInput(path string) (int, bool) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, false
	}
	var evBits [4]byte
	var keyBits [96]byte
	var relBits [4]byte
	var absBits [8]byte
	if !readEvBits(fd, 0, evBits[:]) {
		unix.Close(fd)
		return -1, false
	}
	readEvBits(fd, 0x01, keyBits[:])
	readEvBits(fd, 0x02, relBits[:])
	readEvBits(fd, 0x03, absBits[:])
	if !isHumanInputDevice(evBits[:], keyBits[:], relBits[:], absBits[:]) {
		unix.Close(fd)
		return -1, false
	}
	return fd, true
}

// WatchInput watches /dev/input/event* read-only (never grabbing devices) and
// calls onActivity when keyboard, mouse, trackpad, or touch events arrive.
// Hot-plugged devices are discovered via inotify on /dev/input.
func (l *Linux) WatchInput(ctx context.Context, onActivity func()) {
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		return
	}
	defer unix.Close(epfd)

	var wakePipe [2]int
	if err := unix.Pipe2(wakePipe[:], unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		return
	}
	defer unix.Close(wakePipe[0])
	wakeDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
		case <-wakeDone:
		}
		unix.Close(wakePipe[1])
	}()
	defer close(wakeDone)

	_ = unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, wakePipe[0], &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(wakePipe[0])})

	inofd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err == nil {
		defer unix.Close(inofd)
		if _, werr := unix.InotifyAddWatch(inofd, "/dev/input", unix.IN_CREATE|unix.IN_ATTRIB); werr == nil {
			_ = unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, inofd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(inofd)})
		} else {
			inofd = -1
		}
	} else {
		inofd = -1
	}

	byPath := map[string]int{}
	byFD := map[int]string{}
	addDev := func(path string) {
		if _, exists := byPath[path]; exists {
			return
		}
		fd, ok := openHumanInput(path)
		if !ok {
			return
		}
		if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}); err != nil {
			unix.Close(fd)
			return
		}
		byPath[path] = fd
		byFD[fd] = path
	}
	removeFD := func(fd int) {
		path, ok := byFD[fd]
		if !ok {
			return
		}
		delete(byFD, fd)
		delete(byPath, path)
		_ = unix.EpollCtl(epfd, unix.EPOLL_CTL_DEL, fd, nil)
		unix.Close(fd)
	}
	defer func() {
		for fd := range byFD {
			unix.Close(fd)
		}
	}()
	scan := func() {
		matches, _ := filepath.Glob("/dev/input/event*")
		for _, m := range matches {
			addDev(m)
		}
	}
	scan()

	events := make([]unix.EpollEvent, 16)
	buf := make([]byte, 4096)
	var lastReported time.Time
	for ctx.Err() == nil {
		n, err := unix.EpollWait(epfd, events, -1)
		if err != nil {
			if err == syscall.EINTR {
				continue
			}
			return
		}
		sawInput := false
		for i := 0; i < n; i++ {
			fd := int(events[i].Fd)
			if fd == wakePipe[0] {
				return
			}
			if fd == inofd {
				for {
					if _, rerr := unix.Read(inofd, buf); rerr != nil {
						break
					}
				}
				scan()
				continue
			}
			if events[i].Events&(unix.EPOLLERR|unix.EPOLLHUP) != 0 {
				removeFD(fd)
				continue
			}
			for {
				r, rerr := unix.Read(fd, buf)
				if r > 0 {
					sawInput = true
				}
				if rerr != nil {
					if rerr == syscall.EAGAIN || rerr == syscall.EWOULDBLOCK {
						break
					}
					removeFD(fd)
					break
				}
				if r == 0 {
					break
				}
			}
		}
		if sawInput && time.Since(lastReported) >= time.Second {
			lastReported = time.Now()
			onActivity()
		}
	}
}
