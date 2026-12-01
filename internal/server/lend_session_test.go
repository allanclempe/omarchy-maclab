package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/reports"
	"github.com/omacom/omarchy-maclab/internal/sshsig"
)

func TestLabLendAtomicEnrollmentAndMacSignIn(t *testing.T) {
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)
	ravi.did("/people/mark", "handle", "edith", "as", "m-team")
	ravi.did("/people/mark", "handle", "grace", "as", "invite")
	edith, grace := l.signedIn(edithID), l.signedIn(graceID)

	// 1. M team volunteer lends a Mac: enrolled + Mac handle arrives validated.
	start, proof := l.startLend([]string{"apple," + lendModelID, "apple,t6000"}, true)
	if start.ConfirmURL != labAddress+"/lend/confirm" || len(start.Code) != 9 || start.Code[4] != '-' {
		t.Fatalf("unexpected LendStart: %+v", start)
	}
	if w := edith.post("/lend/confirm", "code", strings.ToLower(strings.ReplaceAll(start.Code, "-", ""))); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), lendModelName) {
		t.Fatalf("code lookup failed: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	// Missing terms checkbox is refused without ending the session.
	edith.refused("accept the terms", "/lend/confirm/approve", "code", start.Code, "name", "edith-m1")
	w := edith.post("/lend/confirm/approve", "code", start.Code, "name", "edith-m1", "accept_terms", termsSum())
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="lend-done"`) {
		t.Fatalf("approve failed: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	st := l.pollLend(start.ID)
	if st.State != api.LendStateApproved || st.Token == "" || st.TermsSHA256 != termsSum() || !st.Verified || st.Handle != "edith" {
		t.Fatalf("unexpected LendStatus: %+v", st)
	}
	// Tampered signature must be refused before creating any device.
	badBody, _ := json.Marshal(api.EnrollRequest{
		Token: st.Token, ActivationKey: keyA, TermsSHA256: termsSum(),
		SignIn: &api.SignInProof{PublicKey: proof.PublicKey, Signature: "not a sig"},
	})
	if w := l.asMac("POST", "/api/agent/enroll", "", string(badBody)); w.Code != http.StatusForbidden {
		t.Fatalf("bad signature enrolled: %d %s", w.Code, w.Body)
	}
	if l.s.dev("edith-m1") != nil {
		t.Fatal("device created despite invalid Machine key signature")
	}
	// Valid signature enrolls and validates Mac handle atomically.
	okBody, _ := json.Marshal(api.EnrollRequest{
		Token: st.Token, ActivationKey: keyA, TermsSHA256: termsSum(), SignIn: proof,
	})
	ew := l.asMac("POST", "/api/agent/enroll", "", string(okBody))
	var er api.EnrollResponse
	if ew.Code != http.StatusOK || json.Unmarshal(ew.Body.Bytes(), &er) != nil {
		t.Fatalf("enroll: %d %s", ew.Code, ew.Body)
	}
	if er.Name != "edith-m1" || er.Handle != "edith" || er.HandleState != reports.HandleValidated {
		t.Fatalf("EnrollResponse = %+v, want handle=edith state=validated", er)
	}
	v := l.s.dev("edith-m1")
	h := l.s.macHandleOf(v.snapshot().DeviceKey)
	if h.Handle != "edith" || h.State != reports.HandleValidated {
		t.Fatalf("Mac handle = %+v, want validated @edith", h)
	}

	// 2. External volunteer lends a brand-new uncatalogued board: falls back to raw board id, arrives not_on_team.
	start2, proof2 := l.startLend([]string{"apple,j999s", "apple,arm-platform"}, false)
	lookup2 := grace.post("/lend/confirm", "code", start2.Code).Body.String()
	if !strings.Contains(lookup2, "apple,j999s") || !strings.Contains(lookup2, `value="apple-j999s"`) {
		t.Fatalf("uncatalogued board fallback missing:\n%s", lookup2)
	}
	if w := grace.post("/lend/confirm/approve", "code", start2.Code, "name", "", "accept_terms", termsSum()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Confirmed for apple-j999s.") {
		t.Fatalf("approve uncatalogued board: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	st2 := l.pollLend(start2.ID)
	body2, _ := json.Marshal(api.EnrollRequest{Token: st2.Token, ActivationKey: keyB, TermsSHA256: termsSum(), SignIn: proof2})
	ew2 := l.asMac("POST", "/api/agent/enroll", "", string(body2))
	var er2 api.EnrollResponse
	if ew2.Code != http.StatusOK || json.Unmarshal(ew2.Body.Bytes(), &er2) != nil {
		t.Fatalf("enroll uncatalogued: %d %s", ew2.Code, ew2.Body)
	}
	if er2.Name != "apple-j999s" || er2.Handle != "grace" || er2.HandleState != reports.HandleNotOnTeam {
		t.Fatalf("external volunteer EnrollResponse = %+v, want grace not_on_team", er2)
	}
	if d := l.s.dev("apple-j999s").snapshot(); d.Model != api.ModelDesktop {
		t.Errorf("portable=false Mac got model %q, want desktop", d.Model)
	}
}

func TestLabLendRequestToLendInlineAndUncataloguedBoard(t *testing.T) {
	l, _ := lendLab(t)
	linus := l.signedIn(linusID)

	start, _ := l.startLend([]string{"apple,j888c", "apple,arm-platform"}, true)
	w := linus.post("/lend/confirm", "code", start.Code)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `action="/lend/request"`) || !strings.Contains(w.Body.String(), `value="apple-j888c"`) {
		t.Fatalf("inline request form missing: %d %s", w.Code, w.Body.String())
	}
	// Terminal immediately learns RequestNeeded and exits cleanly.
	st := l.pollLend(start.ID)
	if st.State != api.LendStateRequestNeeded || !strings.Contains(st.Message, "leave from a Maintainer") {
		t.Fatalf("expected request_needed, got %+v", st)
	}
	// Submitting the pre-filled uncatalogued board model succeeds.
	linus.did("/lend/request", "model", "apple-j888c", "note", "brand new M6 test box")
	page := linus.do("GET", "/lend", "").Body.String()
	if !strings.Contains(page, "apple,j888c") || !strings.Contains(page, "Waiting since") {
		t.Fatalf("waiting request page missing model:\n%s", page)
	}
}

func TestLabLendReplacesExistingMacSignInWithConfirmationAndAudit(t *testing.T) {
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)
	ravi.did("/people/mark", "handle", "edith", "as", "m-team")
	ravi.did("/people/mark", "handle", "grace", "as", "invite")
	edith := l.signedIn(edithID)

	// Pre-sign this Machine key as @grace (standalone Mac sign-in).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubStr := sshsig.PublicKey(pub)
	machineID, err := l.s.macSignIns.MachineIDOf(pubStr)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.s.macSignIns.SignInMachine(machineID, graceID, "grace"); err != nil {
		t.Fatal(err)
	}

	start, proof := l.startLendWithKey([]string{"apple," + lendModelID}, true, priv, pubStr)
	lookup := edith.post("/lend/confirm", "code", start.Code).Body.String()
	if !strings.Contains(lookup, "replace_signin") || !strings.Contains(lookup, "@grace") {
		t.Fatalf("expected replacement warning/checkbox for @grace:\n%s", lookup)
	}
	// Without checking replace_signin, approval is refused.
	edith.refused("replacing this Mac's current sign-in (@grace)", "/lend/confirm/approve", "code", start.Code, "name", "reassigned-mac", "accept_terms", termsSum())
	// With replace_signin=yes, approval succeeds and enrollment replaces the sign-in and audits it.
	if w := edith.post("/lend/confirm/approve", "code", start.Code, "name", "reassigned-mac", "accept_terms", termsSum(), "replace_signin", "yes"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="lend-done"`) {
		t.Fatalf("approve replacement: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	st := l.pollLend(start.ID)
	body, _ := json.Marshal(api.EnrollRequest{Token: st.Token, ActivationKey: keyA, TermsSHA256: termsSum(), SignIn: proof})
	ew := l.asMac("POST", "/api/agent/enroll", "", string(body))
	var er api.EnrollResponse
	if ew.Code != http.StatusOK || json.Unmarshal(ew.Body.Bytes(), &er) != nil || er.Handle != "edith" || er.HandleState != reports.HandleValidated {
		t.Fatalf("enroll replacement: %d %s %+v", ew.Code, ew.Body, er)
	}
	if !strings.Contains(strings.Join(l.recorded(), "\n"), "signed reassigned-mac in while lending, replacing its Mac handle @grace") {
		t.Errorf("missing replacement audit line:\n%s", strings.Join(l.recorded(), "\n"))
	}
}

func TestLabLendCancelExpiryPreviewAndSecretScrubbing(t *testing.T) {
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)

	// Cancel in browser resolves waiting terminal immediately.
	start, _ := l.startLend([]string{"apple," + lendModelID}, true)
	if w := ravi.post("/lend/confirm/cancel", "code", start.Code); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Cancelled") {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if st := l.pollLend(start.ID); st.State != api.LendStateRefused || !strings.Contains(st.Message, "Cancelled") {
		t.Fatalf("cancelled session state = %+v", st)
	}
	// Code cannot be reused after cancel.
	ravi.refused("unknown, expired or already used", "/lend/confirm", "code", start.Code)

	// Expiry after 10 minutes.
	start2, _ := l.startLend([]string{"apple," + lendModelID}, true)
	l.clock.Advance(11 * time.Minute)
	ravi.refused("unknown, expired or already used", "/lend/confirm", "code", start2.Code)
	if st := l.pollLend(start2.ID); st.State != api.LendStateRefused || !strings.Contains(st.Message, "in time") {
		t.Fatalf("expired session state = %+v", st)
	}

	// secretFreePath scrubs /api/lend/sessions/<secret>.
	if got := secretFreePath("/api/lend/sessions/" + start.ID); got != "/api/lend/sessions/-" {
		t.Errorf("secretFreePath = %q, want /api/lend/sessions/-", got)
	}

	// Preview refuses /api/lend/start.
	lp := rolesLab(t, func(c *Config) {
		c.Preview = true
		c.MachineIDKey = testMachineIDKey()
	})
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	body, _ := json.Marshal(api.LendStartRequest{Compatible: []string{"apple," + lendModelID}, MachinePublicKey: sshsig.PublicKey(pub)})
	if w := lp.asMac("POST", "/api/lend/start", "", string(body)); w.Code != http.StatusForbidden {
		t.Errorf("Preview POST /api/lend/start: %d %s", w.Code, w.Body)
	}
}
