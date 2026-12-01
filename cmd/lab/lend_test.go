package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestLabLendStopsOnPrecheckBeforeServerAndContinuesWithAndTest(t *testing.T) {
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
		out:        &out,
		errw:       &errw,
	}

	if err := runLabLend(context.Background(), []string{"--server", srv.URL}, env); err == nil || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("expected passphrase stop, got %v", err)
	}
	if calledServer || tested {
		t.Fatalf("server called=%v tested=%v, want false/false", calledServer, tested)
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
	agentSig := sshsig.Sign(releasePriv, agent.ReleaseNamespace, agentBytes)
	const (
		challenge   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		enrollToken = "enr_0123456789abcdef0123456789abcdef"
		termsSHA    = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	)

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
		case r.Method == "GET" && r.URL.Path == "/api/lend/sessions/sess-secret-id":
			polls++
			if polls == 1 {
				json.NewEncoder(w).Encode(api.LendStatus{ID: "sess-secret-id", State: api.LendStateWaiting})
				return
			}
			json.NewEncoder(w).Encode(api.LendStatus{
				ID:          "sess-secret-id",
				State:       api.LendStateApproved,
				Name:        "macbook-pro-14-m1-pro",
				Token:       enrollToken,
				TermsSHA256: termsSHA,
				Handle:      "maralcbr",
				Verified:    true,
				Message:     "Confirmed for macbook-pro-14-m1-pro as @maralcbr.",
			})
		case r.Method == "GET" && r.URL.Path == "/api/join/lab-agent":
			if r.Header.Get("Authorization") != "Bearer "+enrollToken {
				http.Error(w, "bad token", 401)
				return
			}
			w.Write(agentBytes)
		case r.Method == "GET" && r.URL.Path == "/api/join/lab-agent.sig":
			if r.Header.Get("Authorization") != "Bearer "+enrollToken {
				http.Error(w, "bad token", 401)
				return
			}
			w.Write(agentSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var gotArgs []string
	var gotToken string
	var gotProof api.SignInProof
	tested := false
	var out, errw bytes.Buffer
	env := lendEnv{
		getenv: func(string) string { return "" },
		precheck: func(string) agent.UnprivilegedCheck {
			return agent.UnprivilegedCheck{Compatible: []string{"apple,j314s"}, Portable: true}
		},
		ensureKey: func(func(string) string) (string, ed25519.PrivateKey, string, error) {
			return "/tmp/key", macPriv, macPub, nil
		},
		runSetup: func(ctx context.Context, agentBin string, args []string, token string) error {
			gotArgs = slices.Clone(args)
			gotToken = token
			if i := slices.Index(args, "--sign-in-file"); i >= 0 && i+1 < len(args) {
				b, err := os.ReadFile(args[i+1])
				if err != nil {
					return err
				}
				return json.Unmarshal(b, &gotProof)
			}
			return nil
		},
		runLabTest: func([]string) error { tested = true; return nil },
		releaseKey: releasePub,
		pid:        4242,
		guiUser:    "maralc",
		out:        &out,
		errw:       &errw,
	}

	if err := runLabLend(context.Background(), []string{"--server", srv.URL, "--and-test"}, env); err != nil {
		t.Fatalf("runLabLend: %v", err)
	}
	if !strings.Contains(out.String(), "ABCD-2345") || !strings.Contains(out.String(), "/lend/confirm") || !strings.Contains(out.String(), "█") {
		t.Errorf("missing code/url/QR in output:\n%s", out.String())
	}
	if gotToken != enrollToken {
		t.Errorf("token = %q, want %q", gotToken, enrollToken)
	}
	for _, want := range []string{"--token-stdin", "--accept-terms", termsSHA, "--prompt-tty", "--no-qr", "--gui-user", "maralc", "--wait-pid", "4242"} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("missing setup arg %q in %v", want, gotArgs)
		}
	}
	if gotProof.PublicKey != macPub {
		t.Errorf("proof public key mismatch")
	}
	if err := sshsig.Verify(macPub, api.SignInNamespace, strings.NewReader(challenge), []byte(gotProof.Signature)); err != nil {
		t.Errorf("proof signature invalid: %v", err)
	}
	if !tested {
		t.Errorf("expected --and-test to invoke lab test after setup")
	}

	// Tampered signature must be rejected before setup runs.
	badPriv, badPub := testKeyPair(t)
	_ = badPriv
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
	macPriv, macPub := testKeyPair(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/lend/start":
			json.NewEncoder(w).Encode(api.LendStart{
				ID: "s1", Code: "WXYZ-6789", ConfirmURL: srv.URL + "/lend/confirm",
				Challenge: strings.Repeat("a", 64), Expires: time.Now().Add(10 * time.Minute),
			})
		case r.Method == "GET" && r.URL.Path == "/api/lend/sessions/s1":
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
		getenv:     func(string) string { return "" },
		precheck:   func(string) agent.UnprivilegedCheck { return agent.UnprivilegedCheck{Compatible: []string{"apple,j314s"}} },
		ensureKey:  func(func(string) string) (string, ed25519.PrivateKey, string, error) { return "/tmp/k", macPriv, macPub, nil },
		runSetup:   func(context.Context, string, []string, string) error { setupRan = true; return nil },
		runLabTest: func([]string) error { return nil },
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

func TestWaitForLendSessionDecodesHeldNDJSONStream(t *testing.T) {
	polls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), lendHeldType) {
			http.Error(w, "missing Accept for held stream", 400)
			return
		}
		polls++
		w.Header().Set("Content-Type", lendHeldType)
		io.WriteString(w, "\n\n")
		var st api.LendStatus
		if polls == 1 {
			st = api.LendStatus{ID: "s1", State: api.LendStateWaiting}
		} else {
			st = api.LendStatus{ID: "s1", State: api.LendStateApproved, Token: "enr_abc", Name: "m1-pro"}
		}
		raw, _ := json.Marshal(st)
		json.NewEncoder(w).Encode(api.HeldLine{Result: raw})
	}))
	defer srv.Close()

	st, err := waitForLendSession(context.Background(), srv.Client(), srv.URL, "s1")
	if err != nil {
		t.Fatalf("waitForLendSession: %v", err)
	}
	if polls != 2 || st.State != api.LendStateApproved || st.Token != "enr_abc" {
		t.Fatalf("polls=%d st=%+v", polls, st)
	}
}
