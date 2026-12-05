package macosrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"
)

// macOS's own tools, and the file that names the user it logs in
// automatically.
const (
	fdesetupPath    = "/usr/bin/fdesetup"
	sysadminctlPath = "/usr/sbin/sysadminctl"
	defaultsPath    = "/usr/bin/defaults"
	loginWindowPref = "/Library/Preferences/com.apple.loginwindow"
	kcpasswordPath  = "/etc/kcpassword"
)

// kcpasswordKey is macOS's 11-byte XOR cipher key for /etc/kcpassword.
var kcpasswordKey = []byte{0x7D, 0x89, 0x52, 0x23, 0xD2, 0xBC, 0xDD, 0xEA, 0xA3, 0xB9, 0x1F}

// encodeKCPassword encodes pw in macOS's /etc/kcpassword format (null-terminated,
// padded to a 12-byte multiple, XORed with kcpasswordKey).
func encodeKCPassword(pw string) []byte {
	n := len(pw) + 1
	if rem := n % 12; rem != 0 {
		n += 12 - rem
	}
	buf := make([]byte, n)
	copy(buf, pw)
	for i := range buf {
		buf[i] ^= kcpasswordKey[i%len(kcpasswordKey)]
	}
	return buf
}

// Setup is `sudo lab-macos-runner setup`, at the Mac: it asks on the
// terminal whether to turn FileVault off and whether to log User in
// automatically, two questions, and changes each only on a yes. fdesetup
// and sysadminctl then ask for the password themselves, on the same
// terminal.
type Setup struct {
	// In and Out are the terminal, /dev/tty: never stdin, which may be a
	// pipe. A child given In reads the terminal only when In is a file.
	In  io.Reader
	Out io.Writer
	// User is who ran it with sudo (SUDO_USER): the user to log in.
	User string
	// The tools and paths; "" is macOS's own.
	Fdesetup, Sysadminctl, Defaults, KCPassword string
}

func or(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func (s *Setup) say(f string, a ...any) { fmt.Fprintf(s.Out, f+"\n", a...) }

// ask asks a yes/no question; only y or yes is a yes, and a terminal that
// gives nothing is a no.
func (s *Setup) ask(q string) bool {
	fmt.Fprintf(s.Out, "%s [y/N] ", q)
	a := strings.ToLower(strings.TrimSpace(readLine(s.In)))
	return a == "y" || a == "yes"
}

// readLine reads one line a byte at a time, so that nothing after it is
// taken from the terminal before the next question or tool.
func readLine(r io.Reader) string {
	var b strings.Builder
	one := make([]byte, 1)
	for {
		n, err := r.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				return b.String()
			}
			b.WriteByte(one[0])
		}
		if err != nil {
			return b.String()
		}
	}
}

// readPassword prompts on Out and reads a password from In without echoing when
// In is a terminal.
func (s *Setup) readPassword(prompt string) (string, error) {
	fmt.Fprint(s.Out, prompt)
	if f, ok := s.In.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		b, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(s.Out)
		return string(b), err
	}
	return strings.TrimRight(readLine(s.In), "\r\n"), nil
}

func (s *Setup) output(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return strings.TrimSpace(string(out)), err
}

// run runs a tool that may ask for a password, on the terminal.
func (s *Setup) run(ctx context.Context, name string, args ...string) error {
	c := exec.CommandContext(ctx, name, args...)
	if f, ok := s.In.(*os.File); ok {
		c.Stdin = f
	}
	c.Stdout, c.Stderr = s.Out, s.Out
	return c.Run()
}

func fileVaultOn(ctx context.Context, fdesetup string) (bool, error) {
	out, err := exec.CommandContext(ctx, fdesetup, "isactive").Output()
	switch strings.TrimSpace(string(out)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	if err == nil {
		err = fmt.Errorf("fdesetup isactive said %q", strings.TrimSpace(string(out)))
	}
	return false, err
}

func autoLoginUser(ctx context.Context, defaults string) string {
	out, err := exec.CommandContext(ctx, defaults, "read", loginWindowPref, "autoLoginUser").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var errSetupUser = errors.New("run it with sudo from the account macOS is to log in: sudo lab-macos-runner setup")

// Run asks the two questions and does what was answered yes.
func (s *Setup) Run(ctx context.Context) error {
	if s.User == "" || s.User == "root" {
		return errSetupUser
	}
	fdesetup, defaults := or(s.Fdesetup, fdesetupPath), or(s.Defaults, defaultsPath)
	kcPath := or(s.KCPassword, kcpasswordPath)
	s.say("A macOS run needs nobody at this Mac only when macOS starts and logs %s in by itself. Nothing changes without your yes.", s.User)

	on, err := fileVaultOn(ctx, fdesetup)
	if err != nil {
		return fmt.Errorf("FileVault: %w", err)
	}
	keptOn := false
	if on {
		s.say("\nFileVault is on: at every boot macOS waits for a password typed at the screen.")
		if s.ask("Turn FileVault off (fdesetup disable, which asks for your password)?") {
			if err := s.run(ctx, fdesetup, "disable"); err != nil {
				return fmt.Errorf("fdesetup disable: %w: FileVault is as it was", err)
			}
			s.say("FileVault is being turned off; the disk decrypts in the background.")
		} else {
			keptOn = true
			s.say("FileVault stays on.")
		}
	} else {
		s.say("\nFileVault is off.")
	}

	switch {
	case autoLoginUser(ctx, or(s.Defaults, defaultsPath)) == s.User:
		s.say("macOS logs %s in automatically already.", s.User)
	case keptOn:
		s.say("macOS does not log in automatically while FileVault is on, so this Mac stays Attended: a macOS run waits for a person.")
		return nil
	case s.ask(fmt.Sprintf("\nLog %s in automatically at every boot (writes /etc/kcpassword and loginwindow autoLoginUser; asks for %s's password)?", s.User, s.User)):
		// Avoid sysadminctl -autologin set, which deadlocks inside
		// SecRequiresGracePeriod -> isStorePurchaseEnabled when run under sudo
		// on macOS 27.2. Write /etc/kcpassword (0600) and set autoLoginUser
		// directly instead, never putting the password on any process argv.
		pw, err := s.readPassword(fmt.Sprintf("Password for %s: ", s.User))
		if err != nil || pw == "" {
			return fmt.Errorf("automatic login: no password entered: automatic login is as it was")
		}
		if err := os.WriteFile(kcPath, encodeKCPassword(pw), 0o600); err != nil {
			return fmt.Errorf("write %s: %w: automatic login is as it was", kcPath, err)
		}
		if err := s.run(ctx, defaults, "write", loginWindowPref, "autoLoginUser", "-string", s.User); err != nil {
			os.Remove(kcPath)
			return fmt.Errorf("defaults write autoLoginUser: %w: automatic login is as it was", err)
		}
		s.say("macOS logs %s in automatically from the next boot.", s.User)
	default:
		s.say("Automatic login stays as it is, so this Mac stays Attended: a macOS run waits for a person.")
		return nil
	}
	s.say("\nThe Mac stays Attended until a boot reaches %s's desktop with nobody typing; the runner tells the lab then.", s.User)
	return nil
}
