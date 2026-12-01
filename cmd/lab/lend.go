package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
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

// lendEnv hooks make labLend testable without touching a real Mac or sudo.
type lendEnv struct {
	getenv     func(string) string
	precheck   func(server string) agent.UnprivilegedCheck
	ensureKey  func(func(string) string) (string, ed25519.PrivateKey, string, error)
	runSetup   func(ctx context.Context, agentBin string, args []string, token string) error
	runLabTest func([]string) error
	releaseKey string
	pid        int
	guiUser    string
	out        io.Writer
	errw       io.Writer
}

func defaultLendEnv() lendEnv {
	gui := os.Getenv("USER")
	if gui == "" {
		if u, err := user.Current(); err == nil {
			gui = u.Username
		}
	}
	return lendEnv{
		getenv:     os.Getenv,
		precheck:   agent.UnprivilegedPrecheck,
		ensureKey:  labtest.EnsureMachineKey,
		runSetup:   runSudoSetup,
		runLabTest: labTest,
		releaseKey: agent.ReleaseKey,
		pid:        os.Getpid(),
		guiUser:    gui,
		out:        os.Stdout,
		errw:       os.Stderr,
	}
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
	andTest := fs.Bool("and-test", false, "run lab test right after lending (deferring lab-agent's first check-in until the test finishes)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: lab lend [--server URL] [--ca-file PEM] [--allow-plain-http] [--and-test]")
	}
	server := strings.TrimRight(*serverFlag, "/")
	if server == "" {
		if s := strings.TrimSpace(env.getenv("MACLAB_URL")); s != "" {
			server = strings.TrimRight(s, "/")
		} else {
			server = defaultLendServer
		}
	}
	var caPEM []byte
	if *caFile != "" {
		var err error
		if caPEM, err = labhttp.ReadCAFile(*caFile); err != nil {
			return err
		}
	}
	if err := labhttp.CheckServer(server, *allowPlain); err != nil {
		return err
	}

	pre := env.precheck(server)
	for _, w := range pre.Warnings {
		fmt.Fprintf(env.out, "warning: %s\n", w)
	}
	if len(pre.Stops) > 0 {
		msg := fmt.Sprintf("this Mac cannot join the lab yet:\n  - %s\nNothing was changed, and the lab was told nothing.", strings.Join(pre.Stops, "\n  - "))
		if *andTest {
			fmt.Fprintln(env.out, msg)
			fmt.Fprintln(env.out, "Continuing to lab test...")
			return env.runLabTest(nil)
		}
		return errors.New(msg)
	}

	_, priv, pub, err := env.ensureKey(env.getenv)
	if err != nil {
		return err
	}

	policy := labhttp.Policy{CAPEM: caPEM, AllowPlainHTTP: *allowPlain}
	httpClient, err := policy.Client(60 * time.Second)
	if err != nil {
		return err
	}

	start, err := lendStartSession(ctx, httpClient, server, api.LendStartRequest{
		Compatible:       pre.Compatible,
		MachinePublicKey: pub,
		Portable:         pre.Portable,
	})
	if err != nil {
		return err
	}
	sig := sshsig.Sign(priv, api.SignInNamespace, []byte(start.Challenge))
	proof := api.SignInProof{PublicKey: pub, Signature: string(sig)}

	fmt.Fprintln(env.out)
	if qrText, err := renderTerminalQR(start.ConfirmURL); err == nil {
		fmt.Fprint(env.out, qrText)
		fmt.Fprintln(env.out)
	}
	fmt.Fprintf(env.out, "Open this page in your browser (on this Mac, your phone, or another computer),\nsign in with GitHub, and enter the code below:\n\n  %s\n  Code: %s\n\nWaiting for confirmation until %s...\n",
		start.ConfirmURL, start.Code, start.Expires.Local().Format("15:04"))

	st, err := waitForLendSession(ctx, httpClient, server, start.ID)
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
	dir, err := os.MkdirTemp("", "lab-lend-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	agentPath := filepath.Join(dir, "lab-agent")
	if err := downloadWithToken(ctx, c, server+"/api/join/lab-agent", st.Token, agentPath); err != nil {
		return fmt.Errorf("downloading lab-agent: %w", err)
	}
	if env.releaseKey != "" {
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
		verr := sshsig.Verify(env.releaseKey, agent.ReleaseNamespace, f, sigBytes)
		f.Close()
		if verr != nil {
			return fmt.Errorf("the lab-agent downloaded from %s is not signed by the release key of Omarchy Mac Lab (%v); nothing was run", server, verr)
		}
	}
	if err := os.Chmod(agentPath, 0o755); err != nil {
		return err
	}

	proofPath := filepath.Join(dir, "signin.json")
	proofBytes, _ := json.Marshal(proof)
	if err := os.WriteFile(proofPath, proofBytes, 0o600); err != nil {
		return err
	}

	setupArgs := []string{
		"setup",
		"--server", server,
		"--token-stdin",
		"--accept-terms", st.TermsSHA256,
		"--prompt-tty",
		"--no-qr",
		"--sign-in-file", proofPath,
	}
	if env.guiUser != "" {
		setupArgs = append(setupArgs, "--gui-user", env.guiUser)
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
	return env.runSetup(ctx, agentPath, setupArgs, st.Token)
}

func runSudoSetup(ctx context.Context, agentBin string, args []string, token string) error {
	cmd := exec.CommandContext(ctx, "sudo", append([]string{agentBin}, args...)...)
	cmd.Stdin = strings.NewReader(token + "\n")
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

const lendHeldType = "application/x-ndjson"

func waitForLendSession(ctx context.Context, c *http.Client, server, id string) (api.LendStatus, error) {
	waitSec := max(int(lendPollWait.Seconds()), 1)
	u := fmt.Sprintf("%s/api/lend/sessions/%s?wait=%d", server, url.PathEscape(id), waitSec)
	for {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return api.LendStatus{}, err
		}
		httpReq.Header.Set("User-Agent", "lab/"+version)
		httpReq.Header.Set("Accept", lendHeldType+", application/json")
		resp, err := c.Do(httpReq)
		if err != nil {
			return api.LendStatus{}, fmt.Errorf("waiting for confirmation: %w", err)
		}
		if resp.StatusCode != http.StatusOK {
			msg := readLendError(resp)
			resp.Body.Close()
			return api.LendStatus{}, errors.New(msg)
		}
		st, err := decodeLendStatus(resp)
		resp.Body.Close()
		if err != nil {
			return api.LendStatus{}, err
		}
		if st.State != api.LendStateWaiting {
			return st, nil
		}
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
			return api.LendStatus{}, errors.New("connection lost while waiting for confirmation")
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
		return api.LendStatus{}, fmt.Errorf("labd's answer: %w", err)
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
