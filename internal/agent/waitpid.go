package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// waitPIDFile holds the PID of a `lab lend --and-test` process while `lab test`
// runs right after enrollment: lab-agent holds off checking in until that
// exact process exits (or expires), so the lab's automatic first baseline never
// reboots the Mac mid-test. Lives under /run so a reboot always clears it.
const (
	waitPIDFile = "/run/lab-agent/wait-for-test.json"
	waitPIDMax  = 2 * time.Hour
)

type waitPIDRecord struct {
	PID       int       `json:"pid"`
	StartTime string    `json:"start_time"`
	Expires   time.Time `json:"expires"`
}

func recordWaitPID(path string, pid, uid int, now time.Time) error {
	if pid <= 0 {
		return errors.New("wait-pid must be positive")
	}
	if runtime.GOOS != "linux" {
		return nil
	}
	start, err := procStartTime(pid, uid)
	if err != nil {
		return fmt.Errorf("wait-pid %d: %w", pid, err)
	}
	rec := waitPIDRecord{PID: pid, StartTime: start, Expires: now.Add(waitPIDMax)}
	b, _ := json.Marshal(rec)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomicSecret(path, append(b, '\n'))
}

func writeAtomicSecret(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func waitForTestPID(ctx context.Context, path string, clk Clock, logf func(string, ...any)) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var rec waitPIDRecord
	if json.Unmarshal(b, &rec) != nil || rec.PID <= 0 || rec.StartTime == "" {
		os.Remove(path)
		return
	}
	if !procStillAlive(rec.PID, rec.StartTime) {
		os.Remove(path)
		return
	}
	if logf != nil {
		logf("waiting for local lab test (pid %d) to finish before checking in", rec.PID)
	}
	for ctx.Err() == nil {
		if clk.Now().After(rec.Expires) || !procStillAlive(rec.PID, rec.StartTime) {
			break
		}
		sleepCtx(ctx, clk, time.Second)
	}
	os.Remove(path)
}

func procStillAlive(pid int, wantStart string) bool {
	if runtime.GOOS != "linux" {
		return false
	}
	got, err := procStartTime(pid, -1)
	return err == nil && got == wantStart
}

// procStartTime reads field 22 (starttime) from /proc/<pid>/stat. When uid >= 0
// it also requires the process directory to be owned by uid.
func procStartTime(pid, uid int) (string, error) {
	dir := fmt.Sprintf("/proc/%d", pid)
	st, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if uid >= 0 {
		if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != uid {
			return "", errors.New("process is owned by another user")
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "stat"))
	if err != nil {
		return "", err
	}
	return parseProcStatStartTime(string(b))
}

// parseProcStatStartTime extracts field 22 (starttime) from a /proc/<pid>/stat
// line, safely skipping comm inside parentheses (which may contain spaces or
// parentheses).
func parseProcStatStartTime(line string) (string, error) {
	end := strings.LastIndexByte(line, ')')
	if end < 0 || end+2 >= len(line) {
		return "", errors.New("unexpected /proc/stat format")
	}
	// Fields after ") " start at field 3 (state); field 22 is index 19.
	fields := strings.Fields(line[end+2:])
	if len(fields) <= 19 {
		return "", errors.New("short /proc/stat line")
	}
	if _, err := strconv.ParseUint(fields[19], 10, 64); err != nil {
		return "", fmt.Errorf("invalid starttime %q", fields[19])
	}
	return fields[19], nil
}
