package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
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
	lookupW := edith.post("/lend/confirm", "code", strings.ToLower(strings.ReplaceAll(start.Code, "-", "")))
	lookupBody := lookupW.Body.String()
	if lookupW.Code != http.StatusOK || !strings.Contains(lookupBody, lendModelName) || !strings.Contains(lookupBody, "Qualification") || !strings.Contains(lookupBody, "restarts the Mac twice") {
		t.Fatalf("code lookup missing model/permissions/baseline note: %d %s", lookupW.Code, refusalIn(lookupBody))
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
	// Grant is persisted in SQLite lend_grants alongside the token.
	if n := l.count(`SELECT count(*) FROM lend_grants WHERE token_hash = ?`, hashSecret(st.Token)); n != 1 {
		t.Fatalf("expected 1 persisted lend_grant row, got %d", n)
	}
	// Missing or tampered signature must be refused BEFORE binding or creating any device.
	for name, badProof := range map[string]*api.SignInProof{
		"nil proof": nil,
		"bad sig":   {PublicKey: proof.PublicKey, Signature: "not a sig"},
	} {
		chkBody, _ := json.Marshal(api.JoinCheckRequest{ActivationKey: keyA, SignIn: badProof})
		if cw := l.asMac("POST", "/api/join/check", st.Token, string(chkBody)); cw.Code != http.StatusForbidden {
			t.Fatalf("join/check %s: %d %s", name, cw.Code, cw.Body)
		}
		badBody, _ := json.Marshal(api.EnrollRequest{
			Token: st.Token, ActivationKey: keyA, TermsSHA256: termsSum(), SignIn: badProof,
		})
		if ew := l.asMac("POST", "/api/agent/enroll", "", string(badBody)); ew.Code != http.StatusForbidden {
			t.Fatalf("enroll %s: %d %s", name, ew.Code, ew.Body)
		}
		if l.s.dev("edith-m1") != nil {
			t.Fatalf("device created despite %s", name)
		}
		if n := l.count(`SELECT count(*) FROM join_commands WHERE bound_to != ''`); n != 0 {
			t.Fatalf("token bound despite %s", name)
		}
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
	// Used grant is cleaned up after commit.
	if n := l.count(`SELECT count(*) FROM lend_grants WHERE token_hash = ?`, hashSecret(st.Token)); n != 0 {
		t.Errorf("lend_grant not deleted after enrollment (%d)", n)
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

func TestLabLendRequiresMachineKeyProofBeforeLookup(t *testing.T) {
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	body, _ := json.Marshal(api.LendStartRequest{Compatible: []string{"apple," + lendModelID}, MachinePublicKey: sshsig.PublicKey(pub)})
	w := l.asMac("POST", "/api/lend/start", "", string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	var start api.LendStart
	json.Unmarshal(w.Body.Bytes(), &start)
	// Before POST /api/lend/session/proof, code lookup must fail (no handle probing).
	ravi.refused("unknown, expired or already used", "/lend/confirm", "code", start.Code)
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

func TestLabLendReplacesExistingMacSignInWithBoundConsentAndRollback(t *testing.T) {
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
	acctMatch := regexp.MustCompile(`name="replace_account_id" value="([0-9]+)"`).FindStringSubmatch(lookup)
	atMatch := regexp.MustCompile(`name="replace_signed_at" value="([0-9]+)"`).FindStringSubmatch(lookup)
	if acctMatch == nil || atMatch == nil || acctMatch[1] != strconv.Itoa(graceID) {
		t.Fatalf("missing bound replacement fields in confirm page:\n%s", lookup)
	}

	// Without checking replace_signin or with wrong replace_signed_at, approval is refused.
	edith.refused("replacing this Mac's current sign-in (@grace)", "/lend/confirm/approve", "code", start.Code, "name", "reassigned-mac", "accept_terms", termsSum())
	edith.refused("replacing this Mac's current sign-in (@grace)", "/lend/confirm/approve", "code", start.Code, "name", "reassigned-mac", "accept_terms", termsSum(),
		"replace_signin", "yes", "replace_account_id", acctMatch[1], "replace_signed_at", "1")

	// With exact bound consent, approval succeeds.
	if w := edith.post("/lend/confirm/approve", "code", start.Code, "name", "reassigned-mac", "accept_terms", termsSum(),
		"replace_signin", "yes", "replace_account_id", acctMatch[1], "replace_signed_at", atMatch[1]); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="lend-done"`) {
		t.Fatalf("approve replacement: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	st := l.pollLend(start.ID)

	// If another sign-in replaces the Machine key between approval and hEnroll,
	// hEnroll must refuse AND roll back labd.db cleanly (no device created).
	l.clock.Advance(time.Second)
	if _, _, err := l.s.macSignIns.SignInMachine(machineID, linusID, "linus"); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(api.EnrollRequest{Token: st.Token, ActivationKey: keyA, TermsSHA256: termsSum(), SignIn: proof})
	if ew := l.asMac("POST", "/api/agent/enroll", "", string(body)); ew.Code != http.StatusConflict {
		t.Fatalf("expected 409 when sign-in changed before enroll, got %d %s", ew.Code, ew.Body)
	}
	if l.s.dev("reassigned-mac") != nil || l.count(`SELECT count(*) FROM devices WHERE name = 'reassigned-mac'`) != 0 {
		t.Fatal("device was persisted despite sign-in mismatch")
	}

	// Fresh session replacing @linus succeeds and audits the actual replacement.
	start2, proof2 := l.startLendWithKey([]string{"apple," + lendModelID}, true, priv, pubStr)
	lookup2 := edith.post("/lend/confirm", "code", start2.Code).Body.String()
	acct2 := regexp.MustCompile(`name="replace_account_id" value="([0-9]+)"`).FindStringSubmatch(lookup2)
	at2 := regexp.MustCompile(`name="replace_signed_at" value="([0-9]+)"`).FindStringSubmatch(lookup2)
	if acct2 == nil || at2 == nil || acct2[1] != strconv.Itoa(linusID) {
		t.Fatalf("expected bound @linus replacement fields:\n%s", lookup2)
	}
	if w := edith.post("/lend/confirm/approve", "code", start2.Code, "name", "reassigned-mac", "accept_terms", termsSum(),
		"replace_signin", "yes", "replace_account_id", acct2[1], "replace_signed_at", at2[1]); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `id="lend-done"`) {
		t.Fatalf("approve second replacement: %d %s", w.Code, refusalIn(w.Body.String()))
	}
	st2 := l.pollLend(start2.ID)
	body2, _ := json.Marshal(api.EnrollRequest{Token: st2.Token, ActivationKey: keyB, TermsSHA256: termsSum(), SignIn: proof2})
	ew := l.asMac("POST", "/api/agent/enroll", "", string(body2))
	var er api.EnrollResponse
	if ew.Code != http.StatusOK || json.Unmarshal(ew.Body.Bytes(), &er) != nil || er.Handle != "edith" || er.HandleState != reports.HandleValidated {
		t.Fatalf("enroll replacement: %d %s %+v", ew.Code, ew.Body, er)
	}
	if !strings.Contains(strings.Join(l.recorded(), "\n"), "signed reassigned-mac in while lending, replacing its Mac handle @linus") {
		t.Errorf("missing replacement audit line:\n%s", strings.Join(l.recorded(), "\n"))
	}
}

func TestLabLendCancelExpiryPreviewAndNoURLSecret(t *testing.T) {
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)

	// GET /lend/confirm never prefills ?code= from URL.
	if w := ravi.do("GET", "/lend/confirm?code=ABCD-2345", ""); strings.Contains(w.Body.String(), "ABCD-2345") && strings.Contains(w.Body.String(), `value="ABCD-2345"`) {
		t.Error("GET /lend/confirm must not prefill code from URL query")
	}

	// Cancel in browser resolves waiting terminal immediately; second cancel fails cleanly.
	start, _ := l.startLend([]string{"apple," + lendModelID}, true)
	if w := ravi.post("/lend/confirm/cancel", "code", start.Code); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Cancelled") {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	if st := l.pollLend(start.ID); st.State != api.LendStateRefused || !strings.Contains(st.Message, "Cancelled") {
		t.Fatalf("cancelled session state = %+v", st)
	}
	ravi.refused("unknown, expired or already used", "/lend/confirm/cancel", "code", start.Code)
	ravi.refused("unknown, expired or already used", "/lend/confirm", "code", start.Code)

	// Expiry after 10 minutes.
	start2, _ := l.startLend([]string{"apple," + lendModelID}, true)
	l.clock.Advance(11 * time.Minute)
	ravi.refused("unknown, expired or already used", "/lend/confirm", "code", start2.Code)
	if st := l.pollLend(start2.ID); st.State != api.LendStateRefused || !strings.Contains(st.Message, "in time") {
		t.Fatalf("expired session state = %+v", st)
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
