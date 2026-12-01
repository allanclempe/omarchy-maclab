package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omacom/omarchy-maclab/internal/agent"
	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/sshsig"
)

func testKeyPair(t *testing.T) (ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv, sshsig.PublicKey(pub)
}

func TestLabLendFailsClosedWithoutReleaseKey(t *testing.T) {
	calledServer := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calledServer = true
		http.Error(w, "should not be reached", 500)
	}))
	defer srv.Close()

	var out, errw bytes.Buffer
	env := lendEnv{
		getenv: func(string) string { return "" },
		precheck: func(string) agent.UnprivilegedCheck {
			return agent.UnprivilegedCheck{Compatible: []string{"apple,j314s"}}
		},
		runLabTest: func([]string) error { return nil },
		releaseKey: "",
		out:        &out,
		errw:       &errw,
	}
	if err := runLabLend(context.Background(), []string{"--server", srv.URL}, env); err == nil || !strings.Contains(err.Error(), "no pinned release key") {
		t.Fatalf("expected fail-closed release key error, got %v", err)
	}
	if calledServer {
		t.Fatal("server reached despite missing release key")
	}
}

func TestLabLendStopsOnPrecheckBeforeServerAndContinuesWithAndTest(t *testing.T) {
	_, releasePub := testKeyPair(t)
	calledServer := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calledServer = true
		http.Error(w, "should not be reached", 500)
	}))
	defer srv.Close()

	var out, errw bytes.Buffer
	tested := false
	env := lendEnv{
		getenv: func(string) string { return "" },
		precheck: func(string) agent.UnprivilegedCheck {
			return agent.UnprivilegedCheck{Stops: []string{"the disk waits for a passphrase"}}
		},
		runLabTest: func([]string) error { tested = true; return nil },
		releaseKey: releasePub,
		out:        &out,
		errw:       &errw,
	}

	if err := runLabLend(context.Background(), []string{"--server", srv.URL}, env); err == nil || !strings.Contains(err.Error(), "pre-check failed") {
		t.Fatalf("expected pre-check stop, got %v", err)
	}
	if calledServer || tested || !strings.Contains(errw.String(), "passphrase") {
		t.Fatalf("server called=%v tested=%v errw=%q", calledServer, tested, errw.String())
	}

	// With --and-test, a precheck stop still continues into lab test.
	if err := runLabLend(context.Background(), []string{"--server", srv.URL, "--and-test"}, env); err != nil {
		t.Fatalf("--and-test on precheck stop: %v", err)
	}
	if calledServer || !tested {
		t.Fatalf("server called=%v tested=%v, want false/true", calledServer, tested)
	}
}

func TestLabLendVerifiesAgentSignatureAndRunsSetup(t *testing.T) {
	releasePriv, releasePub := testKeyPair(t)
	macPriv, macPub := testKeyPair(t)
	agentBytes := []byte("#!/bin/sh\necho fake-agent\n")
	agentSum := sha256.Sum256(agentBytes)
	wantSHA := hex.EncodeToString(agentSum[:])
	agentSig := sshsig.Sign(releasePriv, agent.ReleaseNamespace, agentBytes)
	const (
		challenge   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		enrollToken = "enr_0123456789abcdef0123456789abcdef"
		termsSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

	proved := false
	polls := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/lend/start":
			var req api.LendStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if req.MachinePublicKey != macPub || !slices.Equal(req.Compatible, []string{"apple,j314s"}) || !req.Portable {
				http.Error(w, "bad start request", 400)
				return
			}
			json.NewEncoder(w).Encode(api.LendStart{
				ID:         "sess-secret-id",
				Code:       "ABCD-2345",
				ConfirmURL: srv.URL + "/lend/confirm",
				Challenge:  challenge,
				Expires:    time.Now().Add(10 * time.Minute),
			})
		case r.Method == "POST" && r.URL.Path == "/api/lend/session/proof":
			if r.Header.Get("Authorization") != "Bearer sess-secret-id" {
				http.Error(w, "missing bearer", 401)
				return
			}
			var proof api.SignInProof
			if err := json.NewDecoder(r.Body).Decode(&proof); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if err := sshsig.Verify(macPub, api.SignInNamespace, strings.NewReader(challenge), []byte(proof.Signature)); err != nil {
				http.Error(w, "bad proof", 403)
				return
			}
			proved = true
			json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case r.Method == "GET" && r.URL.Path == "/api/lend/session":
			if r.Header.Get("Authorization") != "Bearer sess-secret-id" {
				http.Error(w, "missing bearer", 401)
				return
			}
			polls++
			if polls == 1 {
				json.NewEncoder(w).Encode(api.LendStatus{ID: "sess-secret-id", State: api.LendStateWaiting})
				return
			}
			json.NewEncoder(w).Encode(api.LendStatus{
				ID:          "sess-secret-id",
				State:       api.LendStateApproved,
				Name:        "m1-pro",
				Token:       enrollToken,
				TermsSHA256: termsSHA,
				Handle:      "edith",
				Verified:    true,
				Message:     "Confirmed for m1-pro as @edith.",
			})
		case r.Method == "GET" && r.URL.Path == "/api/join/lab-agent":
			if r.Header.Get("Authorization") != "Bearer "+enrollToken {
				http.Error(w, "unauthorized", 401)
				return
			}
			w.Write(agentBytes)
		case r.Method == "GET" && r.URL.Path == "/api/join/lab-agent.sig":
			if r.Header.Get("Authorization") != "Bearer "+enrollToken {
				http.Error(w, "unauthorized", 401)
				return
			}
			w.Write(agentSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var gotArgs []string
	var gotStdin string
	tested := false
	var out, errw bytes.Buffer
	env := lendEnv{
		getenv: func(string) string { return "" },
		precheck: func(string) agent.UnprivilegedCheck {
			return agent.UnprivilegedCheck{Compatible: []string{"apple,j314s"}, Portable: true}
		},
		checkTTY: func() error { return nil },
		checkPy:  func() error { return nil },
		ensureKey: func(func(string) string) (string, ed25519.PrivateKey, string, error) {
			return "/tmp/key", macPriv, macPub, nil
		},
		runSetup: func(_ context.Context, _ string, args []string, stdinPayload string) error {
			gotArgs = append([]string(nil), args...)
			gotStdin = stdinPayload
			return nil
		},
		runLabTest: func([]string) error { tested = true; return nil },
		releaseKey: releasePub,
		pid:        4242,
		out:        &out,
		errw:       &errw,
	}

	if err := runLabLend(context.Background(), []string{"--server", srv.URL, "--and-test"}, env); err != nil {
		t.Fatalf("runLabLend: %v", err)
	}
	if !proved {
		t.Fatal("session proof was not submitted before polling")
	}
	if !strings.Contains(out.String(), "ABCD-2345") || !strings.Contains(out.String(), srv.URL+"/lend/confirm") {
		t.Errorf("terminal output missing code/url:\n%s", out.String())
	}
	if strings.Contains(out.String(), enrollToken) {
		t.Error("enrollment token leaked into terminal output")
	}
	for _, want := range []string{"--lend-stdin", "--expected-sha256", wantSHA, "--no-qr", "--prompt-tty", "--wait-pid", "4242", "--accept-terms", termsSHA} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("setup args missing %q: %v", want, gotArgs)
		}
	}
	if slices.Contains(gotArgs, "--gui-user") || slices.Contains(gotArgs, "--sign-in-file") {
		t.Errorf("setup args must not pass caller-controlled --gui-user or --sign-in-file: %v", gotArgs)
	}
	var payload struct {
		Token  string          `json:"token"`
		SignIn api.SignInProof `json:"sign_in"`
	}
	if err := json.Unmarshal([]byte(gotStdin), &payload); err != nil {
		t.Fatalf("parse stdin payload: %v", err)
	}
	if payload.Token != enrollToken || payload.SignIn.PublicKey != macPub {
		t.Errorf("stdin payload mismatch: %+v", payload)
	}
	if err := sshsig.Verify(macPub, api.SignInNamespace, strings.NewReader(challenge), []byte(payload.SignIn.Signature)); err != nil {
		t.Errorf("proof signature invalid: %v", err)
	}
	if !tested {
		t.Errorf("expected --and-test to invoke lab test after setup")
	}

	// Tampered signature must be rejected before setup runs.
	_, badPub := testKeyPair(t)
	env.releaseKey = badPub
	setupRan := false
	env.runSetup = func(context.Context, string, []string, string) error { setupRan = true; return nil }
	polls = 1
	if err := runLabLend(context.Background(), []string{"--server", srv.URL}, env); err == nil || !strings.Contains(err.Error(), "not signed by the release key") {
		t.Fatalf("expected signature rejection, got %v", err)
	}
	if setupRan {
		t.Fatal("setup ran despite bad lab-agent signature")
	}
}

func TestLabLendRequestNeededExitsCleanlyWithoutSudo(t *testing.T) {
	_, releasePub := testKeyPair(t)
	macPriv, macPub := testKeyPair(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/lend/start":
			json.NewEncoder(w).Encode(api.LendStart{
				ID: "s1", Code: "WXYZ-6789", ConfirmURL: srv.URL + "/lend/confirm",
				Challenge: strings.Repeat("a", 64), Expires: time.Now().Add(10 * time.Minute),
			})
		case r.Method == "POST" && r.URL.Path == "/api/lend/session/proof":
			json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		case r.Method == "GET" && r.URL.Path == "/api/lend/session":
			json.NewEncoder(w).Encode(api.LendStatus{
				ID: "s1", State: api.LendStateRequestNeeded,
				Message: "Lending needs leave from a Maintainer first.",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	setupRan := false
	var out bytes.Buffer
	env := lendEnv{
		getenv: func(string) string { return "" },
		precheck: func(string) agent.UnprivilegedCheck {
			return agent.UnprivilegedCheck{Compatible: []string{"apple,j314s"}}
		},
		checkTTY: func() error { return nil },
		ensureKey: func(func(string) string) (string, ed25519.PrivateKey, string, error) {
			return "/tmp/k", macPriv, macPub, nil
		},
		runSetup:   func(context.Context, string, []string, string) error { setupRan = true; return nil },
		runLabTest: func([]string) error { return nil },
		releaseKey: releasePub,
		out:        &out,
		errw:       io.Discard,
	}
	if err := runLabLend(context.Background(), []string{"--server", srv.URL}, env); err != nil {
		t.Fatalf("expected clean exit on RequestNeeded, got %v", err)
	}
	if setupRan || !strings.Contains(out.String(), "needs leave") {
		t.Fatalf("setupRan=%v out=%q", setupRan, out.String())
	}
}

func TestWaitForLendSessionDecodesHeldNDJSONStreamAndRetriesTransientErrors(t *testing.T) {
	oldRetry := lendRetryBase
	lendRetryBase = 5 * time.Millisecond
	t.Cleanup(func() { lendRetryBase = oldRetry })

	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s1" || !strings.Contains(r.Header.Get("Accept"), lendHeldType) {
			http.Error(w, "missing auth or accept", 400)
			return
		}
		polls++
		switch polls {
		case 1:
			// Transient Cloudflare 524 HTML error page.
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("CF-Ray", "abc123-BNE")
			w.WriteHeader(524)
			io.WriteString(w, "<html><body>A timeout occurred</body></html>")
			return
		case 2:
			// Truncated NDJSON stream (keepalives only, connection dropped).
			w.Header().Set("Content-Type", lendHeldType)
			io.WriteString(w, "\n\n")
			return
		case 3:
			w.Header().Set("Content-Type", lendHeldType)
			io.WriteString(w, "\n\n")
			raw, _ := json.Marshal(api.LendStatus{ID: "s1", State: api.LendStateWaiting})
			json.NewEncoder(w).Encode(api.HeldLine{Result: raw})
			return
		default:
			w.Header().Set("Content-Type", lendHeldType)
			io.WriteString(w, "\n")
			raw, _ := json.Marshal(api.LendStatus{ID: "s1", State: api.LendStateApproved, Token: "enr_abc", Name: "m1-pro"})
			json.NewEncoder(w).Encode(api.HeldLine{Result: raw})
		}
	}))
	defer srv.Close()

	st, err := waitForLendSession(context.Background(), srv.Client(), srv.URL, "s1", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("waitForLendSession: %v", err)
	}
	if polls != 4 || st.State != api.LendStateApproved || st.Token != "enr_abc" {
		t.Fatalf("polls=%d st=%+v", polls, st)
	}

	// HTML edge errors must be formatted cleanly, never dumping raw HTML.
	eh := http.Header{}
	eh.Set("Content-Type", "text/html")
	eh.Set("CF-Ray", "999-BNE")
	edgeResp := &http.Response{
		StatusCode: 524,
		Header:     eh,
		Body:       io.NopCloser(strings.NewReader("<html><body>Cloudflare error</body></html>")),
	}
	got := readLendError(edgeResp)
	if strings.Contains(got, "<html") || !strings.Contains(got, "HTTP 524, ray 999-BNE") {
		t.Errorf("readLendError(HTML) = %q", got)
	}
}
