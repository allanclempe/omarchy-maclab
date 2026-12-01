package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"rsc.io/qr"

	"github.com/omacom/omarchy-maclab/internal/agent"
	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/labhttp"
	"github.com/omacom/omarchy-maclab/internal/labtest"
	"github.com/omacom/omarchy-maclab/internal/sshsig"
)

const defaultLendServer = "https://lab.omarchy-mac.org"

// lendPollWait is how long one held poll asks labd to wait before answering.
var lendPollWait = 25 * time.Second

// lendRetryBase is the initial backoff on a transient poll/tunnel error.
var lendRetryBase = time.Second

type lendEnv struct {
	getenv     func(string) string
	precheck   func(server string) agent.UnprivilegedCheck
	checkTTY   func() error
	checkPy    func() error
	ensureKey  func(getenv func(string) string) (string, ed25519.PrivateKey, string, error)
	runSetup   func(ctx context.Context, agentBin string, args []string, stdinPayload string) error
	runLabTest func(args []string) error
	releaseKey string
	pid        int
	out        io.Writer
	errw       io.Writer
}

func defaultLendEnv() lendEnv {
	return lendEnv{
		getenv:   os.Getenv,
		precheck: agent.UnprivilegedPrecheck,
		checkTTY: checkLendInteractive,
		checkPy: func() error {
			if _, err := exec.LookPath("python3"); err != nil {
				return errors.New("lab test needs python3, which isn't installed. Install it with: sudo pacman -S python")
			}
			return nil
		},
		ensureKey: func(getenv func(string) string) (string, ed25519.PrivateKey, string, error) {
			if u, err := user.Current(); err == nil && u.HomeDir != "" {
				return labtest.EnsureHomeMachineKey(u.HomeDir)
			}
			return labtest.EnsureMachineKey(getenv)
		},
		runSetup:   runSudoSetup,
		runLabTest: labTest,
		releaseKey: agent.ReleaseKey,
		pid:        os.Getpid(),
		out:        os.Stdout,
		errw:       os.Stderr,
	}
}

func checkLendInteractive() error {
	if f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
		f.Close()
		return nil
	}
	// Non-PTY SSH can still succeed if passwordless sudo is configured and
	// this Mac is not moving from another lab.
	if err := exec.Command("sudo", "-n", "true").Run(); err == nil {
		return nil
	}
	return errors.New("lab lend needs an interactive terminal for sudo (over SSH, connect with ssh -t)")
}

func labLend(ctx context.Context, args []string) error {
	return runLabLend(ctx, args, defaultLendEnv())
}

func runLabLend(ctx context.Context, args []string, env lendEnv) error {
	fs := flag.NewFlagSet("lend", flag.ContinueOnError)
	fs.SetOutput(env.errw)
	serverFlag := fs.String("server", "", "the Lab address (default "+defaultLendServer+")")
	caFile := fs.String("ca-file", "", "PEM file of CA certificates for labd's https certificate")
	allowPlain := fs.Bool("allow-plain-http", false, "allow an http:// labd on another machine")
	andTest := fs.Bool("and-test", false, "run lab test right after lending finishes (holding off lab-agent check-in until the test exits)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("usage: lab lend [--server URL] [--and-test]")
	}

	server := strings.TrimSpace(*serverFlag)
	if server == "" {
		server = strings.TrimSpace(env.getenv("MACLAB_URL"))
	}
	if server == "" {
		server = defaultLendServer
	}
	server = strings.TrimRight(server, "/")

	var caPEM []byte
	if *caFile != "" {
		var err error
		if caPEM, err = labhttp.ReadCAFile(*caFile); err != nil {
			return err
		}
	}
	policy := labhttp.Policy{CAPEM: caPEM, AllowPlainHTTP: *allowPlain}
	if err := labhttp.CheckServer(server, *allowPlain); err != nil {
		return err
	}
	// Fail closed: never download and run a privileged lab-agent without a
	// compiled-in release key pin.
	if strings.TrimSpace(env.releaseKey) == "" {
		return errors.New("this lab binary has no pinned release key of Omarchy Mac Lab, so it refuses to download and run lab-agent as root; install an official release from https://lab.omarchy-mac.org/install/lab")
	}

	// Unprivileged pre-checks run first, before touching GitHub or sudo.
	pre := env.precheck(server)
	for _, w := range pre.Warnings {
		fmt.Fprintf(env.out, "Warning: %s\n", w)
	}
	if len(pre.Stops) > 0 {
		fmt.Fprintf(env.errw, "This Mac cannot be lent to the lab yet:\n  - %s\nNothing was changed, and the lab was told nothing.\n", strings.Join(pre.Stops, "\n  - "))
		if *andTest {
			fmt.Fprintln(env.out, "\nContinuing to lab test...")
			return env.runLabTest(nil)
		}
		return errors.New("pre-check failed")
	}
	if env.checkTTY != nil {
		if err := env.checkTTY(); err != nil {
			if *andTest {
				fmt.Fprintf(env.errw, "%v\nContinuing to lab test...\n", err)
				return env.runLabTest(nil)
			}
			return err
		}
	}
	if *andTest && env.checkPy != nil {
		if err := env.checkPy(); err != nil {
			return err
		}
	}

	_, privKey, pubKey, err := env.ensureKey(env.getenv)
	if err != nil {
		return fmt.Errorf("Machine key: %w", err)
	}

	httpClient, err := policy.Client(60 * time.Second)
	if err != nil {
		return err
	}

	start, err := lendStartSession(ctx, httpClient, server, api.LendStartRequest{
		Compatible:       pre.Compatible,
		MachinePublicKey: pubKey,
		Portable:         pre.Portable,
	})
	if err != nil {
		return err
	}

	sig := sshsig.Sign(privKey, api.SignInNamespace, []byte(start.Challenge))
	proof := api.SignInProof{PublicKey: pubKey, Signature: string(sig)}
	if err := submitLendProof(ctx, httpClient, server, start.ID, proof); err != nil {
		return err
	}

	fmt.Fprintln(env.out, "")
	fmt.Fprintln(env.out, "Open this address in a browser (on this Mac, another computer, or your phone):")
	fmt.Fprintf(env.out, "  %s\n\n", start.ConfirmURL)
	fmt.Fprintf(env.out, "Sign in with GitHub and enter this code:\n  %s\n\n", start.Code)
	if qrText, err := renderTerminalQR(start.ConfirmURL); err == nil {
		fmt.Fprint(env.out, qrText)
		fmt.Fprintln(env.out, "")
	}
	fmt.Fprintf(env.out, "Waiting for confirmation (expires in %d minutes; Ctrl-C cancels)...\n", max(int(time.Until(start.Expires).Minutes())+1, 1))

	st, err := waitForLendSession(ctx, httpClient, server, start.ID, start.Expires)
	if err != nil {
		return err
	}
	switch st.State {
	case api.LendStateRequestNeeded:
		fmt.Fprintln(env.out, st.Message)
		if *andTest {
			fmt.Fprintln(env.out, "Continuing to lab test...")
			return env.runLabTest(nil)
		}
		return nil
	case api.LendStateRefused:
		if *andTest {
			fmt.Fprintln(env.out, st.Message)
			fmt.Fprintln(env.out, "Continuing to lab test...")
			return env.runLabTest(nil)
		}
		return errors.New(st.Message)
	case api.LendStateApproved:
	default:
		return fmt.Errorf("unexpected lend session state %q", st.State)
	}

	if st.Message != "" {
		fmt.Fprintln(env.out, st.Message)
	}
	if err := finishLendSetup(ctx, httpClient, server, st, proof, *caFile, *allowPlain, *andTest, env); err != nil {
		return err
	}
	if *andTest {
		fmt.Fprintln(env.out, "Starting lab test (lab-agent will check in once the test finishes)...")
		return env.runLabTest(nil)
	}
	return nil
}

func finishLendSetup(ctx context.Context, c *http.Client, server string, st api.LendStatus, proof api.SignInProof, caFile string, allowPlain, andTest bool, env lendEnv) error {
	if strings.TrimSpace(env.releaseKey) == "" {
		return errors.New("refusing to run lab-agent without a pinned release key")
	}
	dir, err := os.MkdirTemp("", "lab-lend-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}

	agentPath := filepath.Join(dir, "lab-agent")
	if err := downloadWithToken(ctx, c, server+"/api/join/lab-agent", st.Token, agentPath); err != nil {
		return fmt.Errorf("downloading lab-agent: %w", err)
	}
	sigPath := filepath.Join(dir, "lab-agent.sig")
	if err := downloadWithToken(ctx, c, server+"/api/join/lab-agent.sig", st.Token, sigPath); err != nil {
		return fmt.Errorf("downloading lab-agent signature: %w", err)
	}
	sigBytes, err := os.ReadFile(sigPath)
	if err != nil {
		return err
	}
	f, err := os.Open(agentPath)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	verr := sshsig.Verify(env.releaseKey, agent.ReleaseNamespace, io.TeeReader(f, hasher), sigBytes)
	f.Close()
	if verr != nil {
		return fmt.Errorf("the lab-agent downloaded from %s is not signed by the release key of Omarchy Mac Lab (%v); nothing was run", server, verr)
	}
	expectedSHA := hex.EncodeToString(hasher.Sum(nil))
	if err := os.Chmod(agentPath, 0o500); err != nil {
		return err
	}

	stdinPayload, err := json.Marshal(struct {
		Token  string          `json:"token"`
		SignIn api.SignInProof `json:"sign_in"`
	}{
		Token:  st.Token,
		SignIn: proof,
	})
	if err != nil {
		return err
	}

	setupArgs := []string{
		"setup",
		"--server", server,
		"--lend-stdin",
		"--expected-sha256", expectedSHA,
		"--accept-terms", st.TermsSHA256,
		"--prompt-tty",
		"--no-qr",
	}
	if caFile != "" {
		setupArgs = append(setupArgs, "--ca-file", caFile)
	}
	if allowPlain {
		setupArgs = append(setupArgs, "--allow-plain-http")
	}
	if andTest && env.pid > 0 {
		setupArgs = append(setupArgs, "--wait-pid", strconv.Itoa(env.pid))
	}
	return env.runSetup(ctx, agentPath, setupArgs, string(stdinPayload))
}

func runSudoSetup(ctx context.Context, agentBin string, args []string, stdinPayload string) error {
	cmd := exec.CommandContext(ctx, "sudo", append([]string{agentBin}, args...)...)
	cmd.Stdin = strings.NewReader(stdinPayload + "\n")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func lendStartSession(ctx context.Context, c *http.Client, server string, req api.LendStartRequest) (*api.LendStart, error) {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/api/lend/start", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("User-Agent", "lab/"+version)
	resp, err := c.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("reaching %s: %w", server, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", readLendError(resp))
	}
	var out api.LendStart
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil {
		return nil, fmt.Errorf("labd's answer: %w", err)
	}
	return &out, nil
}

func submitLendProof(ctx context.Context, c *http.Client, server, id string, proof api.SignInProof) error {
	body, _ := json.Marshal(proof)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, server+"/api/lend/session/proof", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+id)
	httpReq.Header.Set("User-Agent", "lab/"+version)
	resp, err := c.Do(httpReq)
	if err != nil {
		return fmt.Errorf("proving Machine key at %s: %w", server, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(readLendError(resp))
	}
	return nil
}

const lendHeldType = "application/x-ndjson"

var errTransientLendPoll = errors.New("connection lost while waiting for confirmation")

func waitForLendSession(ctx context.Context, c *http.Client, server, id string, expires time.Time) (api.LendStatus, error) {
	waitSec := max(int(lendPollWait.Seconds()), 1)
	u := fmt.Sprintf("%s/api/lend/session?wait=%d", server, waitSec)
	backoff := lendRetryBase
	for {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return api.LendStatus{}, err
		}
		httpReq.Header.Set("Authorization", "Bearer "+id)
		httpReq.Header.Set("User-Agent", "lab/"+version)
		httpReq.Header.Set("Accept", lendHeldType+", application/json")
		resp, err := c.Do(httpReq)
		if err != nil {
			if ctx.Err() != nil {
				return api.LendStatus{}, ctx.Err()
			}
			if !expires.IsZero() && time.Now().After(expires) {
				return api.LendStatus{}, fmt.Errorf("waiting for confirmation at %s: %w", server, err)
			}
			if !sleepLendRetry(ctx, backoff) {
				return api.LendStatus{}, ctx.Err()
			}
			backoff = min(backoff*2, 5*time.Second)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			code := resp.StatusCode
			msg := readLendError(resp)
			resp.Body.Close()
			if isTransientHTTPStatus(code) && (expires.IsZero() || !time.Now().After(expires)) {
				if !sleepLendRetry(ctx, backoff) {
					return api.LendStatus{}, ctx.Err()
				}
				backoff = min(backoff*2, 5*time.Second)
				continue
			}
			return api.LendStatus{}, errors.New(msg)
		}
		st, err := decodeLendStatus(resp)
		resp.Body.Close()
		if err != nil {
			if errors.Is(err, errTransientLendPoll) && (expires.IsZero() || !time.Now().After(expires)) {
				if !sleepLendRetry(ctx, backoff) {
					return api.LendStatus{}, ctx.Err()
				}
				backoff = min(backoff*2, 5*time.Second)
				continue
			}
			return api.LendStatus{}, err
		}
		backoff = lendRetryBase
		if st.State != api.LendStateWaiting {
			return st, nil
		}
	}
}

func isTransientHTTPStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout || (code >= 520 && code <= 530)
}

func sleepLendRetry(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func decodeLendStatus(resp *http.Response) (api.LendStatus, error) {
	if strings.HasPrefix(resp.Header.Get("Content-Type"), lendHeldType) {
		br := bufio.NewReader(io.LimitReader(resp.Body, 64<<10))
		var last []byte
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				break
			}
			if line = bytes.TrimSpace(line); len(line) > 0 {
				last = line
			}
		}
		var hl api.HeldLine
		if last == nil || json.Unmarshal(last, &hl) != nil || (hl.Error == "" && hl.Result == nil) {
			return api.LendStatus{}, errTransientLendPoll
		}
		if hl.Error != "" {
			return api.LendStatus{}, errors.New(hl.Error)
		}
		var st api.LendStatus
		if err := json.Unmarshal(hl.Result, &st); err != nil {
			return api.LendStatus{}, fmt.Errorf("labd's answer: %w", err)
		}
		return st, nil
	}
	var st api.LendStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&st); err != nil {
		return api.LendStatus{}, errTransientLendPoll
	}
	return st, nil
}

func downloadWithToken(ctx context.Context, c *http.Client, target, token, dst string) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("User-Agent", "lab/"+version)
	resp, err := c.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(readLendError(resp))
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, io.LimitReader(resp.Body, 128<<20))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func readLendError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if (resp.StatusCode >= 520 && resp.StatusCode <= 530) || strings.HasPrefix(ct, "text/html") || strings.HasPrefix(http.DetectContentType(b), "text/html") {
		where := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if ray := resp.Header.Get("CF-Ray"); ray != "" && len(ray) <= 64 && !strings.ContainsAny(ray, "<> \t\r\n") {
			where += ", ray " + ray
		}
		return fmt.Sprintf("Omarchy Mac Lab cannot be reached right now (%s). Try again in a moment.", where)
	}
	msg := strings.TrimSpace(string(b))
	var j struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &j) == nil && j.Error != "" {
		msg = j.Error
	}
	if msg == "" {
		return fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return msg
}

func renderTerminalQR(line string) (string, error) {
	c, err := qr.Encode(line, qr.L)
	if err != nil {
		return "", err
	}
	const quiet = 2
	light := func(x, y int) bool { return x < 0 || y < 0 || x >= c.Size || y >= c.Size || !c.Black(x, y) }
	var b strings.Builder
	for y := -quiet; y < c.Size+quiet; y += 2 {
		b.WriteString("\x1b[40;97m")
		for x := -quiet; x < c.Size+quiet; x++ {
			switch top, bottom := light(x, y), light(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String(), nil
}
