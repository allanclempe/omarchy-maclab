package server

// `lab lend`: the single-command Volunteer lending flow.
//
// A person runs `curl -fsSL https://lab.omarchy-mac.org/install/lab | bash`
// (or `lab lend`) on an Omarchy Apple Silicon Mac. After local unprivileged
// pre-checks, `lab lend` calls POST /api/lend/start with the Mac's board
// compatible strings and its desktop user's Machine public key. labd opens a
// short-lived lend session (10 minutes, max 256 concurrent, rate-limited per
// IP) and returns a secret session id for waiting, an 8-character code to
// type on /lend/confirm, and a challenge the Mac signs with its Machine key.
//
// In a browser (on the Mac, a phone, or another computer), the person opens
// /lend/confirm, signs in with GitHub (leaving the browser signed in for My
// Macs; no GitHub token ever touches the Mac), and types the 8-character code.
//   - Without leave to lend: /lend/confirm immediately becomes the Request to
//     lend form with the Mac's detected model pre-filled (or shows their
//     waiting/declined status), and tells the waiting terminal to exit cleanly.
//   - Blocked, Forgotten, or at cap: refused cleanly in browser and terminal.
//   - With leave and under cap: /lend/confirm shows the detected model, an
//     editable suggested Mac name, the Test-machine warning and terms, and (if
//     the Machine key is currently signed in as another account) an explicit
//     replacement checkbox. Approving mints a one-time 10-minute enrollment
//     grant bound to this session's challenge and Machine key.
//
// Neither enrollment nor Mac sign-in takes effect until `lab-agent setup`
// calls POST /api/agent/enroll (hEnroll) with the token and the Machine key's
// signature over the challenge.

import (
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/web"
)

const (
	lendSessionTTL    = 10 * time.Minute
	lendTokenTTL      = 10 * time.Minute
	maxLendSessions   = 256
	lendStartsPerHour = 30
	lendCodeAlphabet  = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

func init() {
	addPage("GET /lend/confirm", web.SignedIn, (*Server).pLendConfirm)
	addPage("POST /lend/confirm", web.SignedIn, (*Server).pLendConfirmLookup)
	addPage("POST /lend/confirm/approve", web.SignedIn, (*Server).pLendConfirmApprove)
	addPage("POST /lend/confirm/cancel", web.SignedIn, (*Server).pLendConfirmCancel)
}

type lendSession struct {
	id        string
	code      string // normalized 8 chars
	challenge string // 64 hex chars
	pubKey    string // canonical "ssh-ed25519 <base64>"
	machineID string
	model     lendModel
	expires   time.Time

	mu     sync.Mutex
	busy   bool
	ended  bool
	status api.LendStatus
	done   chan struct{}
}

func (ls *lendSession) tryClaim(now time.Time) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.busy || ls.ended || now.After(ls.expires) {
		return false
	}
	ls.busy = true
	return true
}

func (ls *lendSession) releaseClaim() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.busy = false
}

func (ls *lendSession) resolve(st api.LendStatus) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.ended {
		return false
	}
	ls.busy = false
	ls.ended = true
	ls.status = st
	close(ls.done)
	return true
}

func (ls *lendSession) current(now time.Time) api.LendStatus {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.ended {
		return ls.status
	}
	if now.After(ls.expires) {
		return api.LendStatus{
			ID:      ls.id,
			Expires: ls.expires,
			State:   api.LendStateRefused,
			Message: "Nobody confirmed lending in time. Nothing was changed: run lab lend again.",
		}
	}
	return api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateWaiting}
}

type lendSessions struct {
	mu     sync.Mutex
	byID   map[string]*lendSession
	byCode map[string]*lendSession
	starts map[string][]time.Time // per-IP timestamps for rate limiting
}

func (p *lendSessions) allowStart(addr string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.starts == nil {
		p.starts = map[string][]time.Time{}
	}
	cut := now.Add(-time.Hour)
	var kept []time.Time
	for _, t := range p.starts[addr] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= lendStartsPerHour {
		p.starts[addr] = kept
		return false
	}
	p.starts[addr] = append(kept, now)
	return true
}

func (p *lendSessions) gcLocked(now time.Time) {
	for h, ls := range p.byID {
		if now.After(ls.expires.Add(lendSessionTTL)) {
			delete(p.byID, h)
			delete(p.byCode, hashSecret(ls.code))
		}
	}
}

func (p *lendSessions) add(ls *lendSession, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID == nil {
		p.byID = map[string]*lendSession{}
		p.byCode = map[string]*lendSession{}
	}
	p.gcLocked(now)
	if len(p.byID) >= maxLendSessions {
		return false
	}
	// Ensure unique code among active sessions.
	for i := 0; i < 8; i++ {
		code := newLendCode()
		ch := hashSecret(code)
		if _, dup := p.byCode[ch]; !dup {
			ls.code = code
			p.byID[hashSecret(ls.id)] = ls
			p.byCode[ch] = ls
			return true
		}
	}
	return false
}

func (p *lendSessions) bySessionID(id string, now time.Time) *lendSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	ls := p.byID[hashSecret(id)]
	if ls == nil {
		return nil
	}
	ls.mu.Lock()
	ended := ls.ended
	ls.mu.Unlock()
	if !ended && now.After(ls.expires.Add(lendSessionTTL)) {
		return nil
	}
	return ls
}

func (p *lendSessions) lookupCode(raw string, now time.Time) *lendSession {
	code := normalizeLendCode(raw)
	if code == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ls := p.byCode[hashSecret(code)]
	if ls == nil || now.After(ls.expires) {
		return nil
	}
	ls.mu.Lock()
	ended := ls.ended
	ls.mu.Unlock()
	if ended {
		return nil
	}
	return ls
}

func (p *lendSessions) dropCode(ls *lendSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byCode, hashSecret(ls.code))
}

func newLendCode() string {
	b := make([]byte, 8)
	rand.Read(b)
	out := make([]byte, 8)
	for i, v := range b {
		out[i] = lendCodeAlphabet[int(v)%len(lendCodeAlphabet)]
	}
	return string(out)
}

func normalizeLendCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if r == '-' || r == ' ' {
			continue
		}
		if !strings.ContainsRune(lendCodeAlphabet, r) {
			return ""
		}
		b.WriteRune(r)
	}
	if b.Len() != 8 {
		return ""
	}
	return b.String()
}

func formatLendCode(code string) string {
	if len(code) != 8 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

// lendGrant ties a short-lived `lab lend` enrollment token to the session's
// challenge and Machine key so hEnroll verifies the signature and completes
// enrollment + Mac sign-in together.
type lendGrant struct {
	Challenge string
	PubKey    string
	MachineID string
	AccountID int64
	Handle    string
	Replace   bool
	WasHandle string
	Expires   time.Time
}

type lendGrants struct {
	mu sync.Mutex
	m  map[string]lendGrant
}

func (g *lendGrants) put(tokHash string, grant lendGrant, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]lendGrant{}
	}
	for k, v := range g.m {
		if now.After(v.Expires) {
			delete(g.m, k)
		}
	}
	g.m[tokHash] = grant
}

func (g *lendGrants) get(tokHash string, now time.Time) (lendGrant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	grant, ok := g.m[tokHash]
	if !ok || now.After(grant.Expires) {
		return lendGrant{}, false
	}
	return grant, true
}

func (g *lendGrants) del(tokHash string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.m, tokHash)
}

// ---- API handlers ----

// hLendStart is POST /api/lend/start: opens a short-lived `lab lend` session.
func (s *Server) hLendStart(w http.ResponseWriter, r *http.Request) {
	switch {
	case s.Preview():
		httpErr(w, http.StatusForbidden, "Omarchy Mac Lab is not open yet and lends no Mac.")
		return
	case s.cfg.GitHub == nil:
		httpErr(w, http.StatusServiceUnavailable, "This lab has no GitHub app to sign you in with.")
		return
	case s.macSignIns == nil || s.reports == nil:
		httpErr(w, http.StatusServiceUnavailable, "This lab signs no Mac in yet: it was given no machine-id key.")
		return
	case s.joinScript(r) == nil:
		httpErr(w, http.StatusServiceUnavailable, "This lab has no lab-agent to hand out yet.")
		return
	}
	now := s.now()
	if !s.lendSessions.allowStart(callerAddr(r), now) {
		httpErr(w, http.StatusTooManyRequests, "Too many lend attempts from this network: wait an hour and try again.")
		return
	}
	var req api.LendStartRequest
	if !decodeBody(w, r, 4<<10, &req) {
		return
	}
	model, ok := lendModelForCompatible(req.Compatible, req.Portable)
	if !ok {
		httpErr(w, http.StatusBadRequest, "this is not an Apple Silicon Mac (no apple, board in compatible)")
		return
	}
	fields := strings.Fields(req.MachinePublicKey)
	if len(fields) != 2 {
		httpErr(w, http.StatusBadRequest, "machine_public_key must be an ed25519 SSH public key")
		return
	}
	pubKey := fields[0] + " " + fields[1]
	machineID, err := s.macSignIns.MachineIDOf(pubKey)
	if err != nil {
		httpErr(w, http.StatusBadRequest, "machine_public_key: %v", err)
		return
	}
	ls := &lendSession{
		id:        randHex(24),
		challenge: randHex(32),
		pubKey:    pubKey,
		machineID: machineID,
		model:     model,
		expires:   now.Add(lendSessionTTL),
		done:      make(chan struct{}),
	}
	if !s.lendSessions.add(ls, now) {
		httpErr(w, http.StatusServiceUnavailable, "labd has %d lend sessions under way already. Try again in a few minutes.", maxLendSessions)
		return
	}
	writeJSON(w, api.LendStart{
		ID:         ls.id,
		Code:       formatLendCode(ls.code),
		ConfirmURL: s.publicBase(r) + "/lend/confirm",
		Challenge:  ls.challenge,
		Expires:    ls.expires,
	})
}

// hLendSessionWait is GET /api/lend/sessions/{id}?wait=SECONDS: long-polls for
// the browser confirmation outcome. Authorized by the unguessable session id.
func (s *Server) hLendSessionWait(w http.ResponseWriter, r *http.Request) {
	ls := s.lendSessions.bySessionID(r.PathValue("id"), s.now())
	if ls == nil {
		if !s.tooManyRefused(w, r) {
			httpErr(w, http.StatusNotFound, "No lend session is under way with that id: it expired, or labd restarted. Run lab lend again.")
		}
		return
	}
	wait := waitFor(r, "wait", 25*time.Second)
	s.held(w, r, func() (any, error) {
		if st := ls.current(s.now()); st.State != api.LendStateWaiting {
			return st, nil
		}
		if rem := ls.expires.Sub(s.now()); rem <= 0 {
			return ls.current(s.now()), nil
		} else if wait > rem {
			wait = rem
		}
		select {
		case <-ls.done:
			return ls.current(s.now()), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-s.clock().After(wait):
		}
		return ls.current(s.now()), nil
	})
}

// ---- Browser confirmation pages (/lend/confirm) ----

type lendConfirmPage struct {
	Code            string
	ModelID         string
	ModelName       string
	Name            string
	Terms           web.Text
	ReplacingHandle string
	Refused         string
	Done            string
	MyMacsHref      string
	// NeedRequest is set when the signed-in person has no leave to lend yet.
	NeedRequest bool
	Waiting     *lendAsked
	Declined    *lendAsked
	// ShowConfirm is true when code matched and the person may confirm lending.
	ShowConfirm bool
	// Preview is true when the lab is in Preview and accepts no lends.
	Preview bool
}

func (s *Server) pLendConfirm(w http.ResponseWriter, r *http.Request) {
	page := lendConfirmPage{Terms: s.termsText(), Preview: s.Preview(), Code: strings.TrimSpace(r.URL.Query().Get("code"))}
	s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Data: page})
}

func (s *Server) pLendConfirmLookup(w http.ResponseWriter, r *http.Request) {
	if s.Preview() {
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusForbidden,
			Data: lendConfirmPage{Terms: s.termsText(), Preview: true, Refused: "Omarchy Mac Lab is not open yet and lends no Mac."}})
		return
	}
	rawCode := r.PostFormValue("code")
	ls := s.lendSessions.lookupCode(rawCode, s.now())
	if ls == nil {
		if s.tooManyRefused(w, r) {
			return
		}
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusUnprocessableEntity,
			Data: lendConfirmPage{Terms: s.termsText(), Code: rawCode, Refused: "That code is unknown, expired or already used. Run lab lend again."}})
		return
	}
	s.renderConfirmForSession(w, r, ls, "", http.StatusOK, "")
}

func (s *Server) renderConfirmForSession(w http.ResponseWriter, r *http.Request, ls *lendSession, typedName string, status int, refused string) {
	p := PersonOf(r)
	code := formatLendCode(ls.code)
	page := lendConfirmPage{
		Code:       code,
		ModelID:    ls.model.ID,
		ModelName:  ls.model.Name,
		Terms:      s.termsText(),
		Refused:    refused,
		MyMacsHref: myMacsPath(*p),
	}
	if s.asksToBeForgotten(p.AccountID) {
		msg := "You asked to be forgotten: you cannot lend a Mac."
		s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRefused, Message: msg})
		page.Refused = msg
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusConflict, Data: page})
		return
	}
	if !p.MayLend() {
		page.NeedRequest = true
		switch q, err := s.store.lastRequest(p.AccountID); {
		case errors.Is(err, sql.ErrNoRows):
			s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRequestNeeded,
				Message: "Lending needs leave from a Maintainer first. Finish your Request to lend in your browser; once approved, run lab lend again."})
		case err != nil:
			s.pageFailed(w, err)
			return
		case q.State == requestWaiting:
			page.Waiting = &lendAsked{When: utcMinute(q.Asked), Model: q.ModelName()}
			s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRequestNeeded,
				Message: "Your Request to lend is waiting for a Maintainer's approval. Once approved, run lab lend again. Nothing was changed on this Mac."})
		case q.State == requestDeclined:
			page.Declined = &lendAsked{When: utcMinute(q.Answered), Model: q.ModelName(), Reason: q.Reason}
			s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRequestNeeded,
				Message: "Your previous Request to lend was declined. You can ask again in your browser; once approved, run lab lend again."})
		}
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusOK, Data: page})
		return
	}
	s.expireJoinCommands()
	l, err := s.lendsOf(*p)
	if err != nil {
		s.pageFailed(w, err)
		return
	}
	if l.Cap != 0 && len(l.Macs) >= l.Cap {
		msg := fmt.Sprintf("You lend %d Macs, which is your cap. One has to Leave first, or a Maintainer raises your cap.", len(l.Macs))
		s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRefused, Message: msg})
		page.Refused = msg
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusConflict, Data: page})
		return
	}
	if free, err := s.reports.MachineKeyFree("", ls.machineID); err != nil {
		s.pageFailed(w, err)
		return
	} else if !free {
		msg := "This Mac's Machine key already belongs to another enrolled Mac in this lab."
		s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRefused, Message: msg})
		page.Refused = msg
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusConflict, Data: page})
		return
	}
	if si, err := s.reports.SignInOf(ls.machineID); err != nil {
		s.pageFailed(w, err)
		return
	} else if si != nil && si.AccountID != p.AccountID {
		page.ReplacingHandle = si.Handle
	}
	page.Name = strings.TrimSpace(typedName)
	if page.Name == "" {
		page.Name = s.suggestedNameFor(ls.model)
	}
	page.ShowConfirm = true
	s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: status, Data: page})
}

func (s *Server) resolveSession(ls *lendSession, st api.LendStatus) bool {
	ok := ls.resolve(st)
	if ok {
		s.lendSessions.dropCode(ls)
	}
	return ok
}

func (s *Server) pLendConfirmApprove(w http.ResponseWriter, r *http.Request) {
	if s.Preview() {
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusForbidden,
			Data: lendConfirmPage{Terms: s.termsText(), Preview: true, Refused: "Omarchy Mac Lab is not open yet and lends no Mac."}})
		return
	}
	ls := s.lendSessions.lookupCode(r.PostFormValue("code"), s.now())
	if ls == nil || !ls.tryClaim(s.now()) {
		if ls == nil && s.tooManyRefused(w, r) {
			return
		}
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusUnprocessableEntity,
			Data: lendConfirmPage{Terms: s.termsText(), Refused: "That code is unknown, expired or already used. Run lab lend again."}})
		return
	}
	claimed := true
	defer func() {
		if claimed {
			ls.releaseClaim()
		}
	}()
	rawName := r.PostFormValue("name")
	terms := s.termsText()
	if r.PostFormValue("accept_terms") != terms.SHA256 {
		s.renderConfirmForSession(w, r, ls, rawName, http.StatusUnprocessableEntity, "Confirm that this is a Test machine and accept the terms first.")
		return
	}
	p := PersonOf(r)
	if s.asksToBeForgotten(p.AccountID) {
		msg := "You asked to be forgotten: you cannot lend a Mac."
		s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRefused, Message: msg})
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusConflict, Data: lendConfirmPage{Terms: terms, Refused: msg}})
		return
	}
	if !p.MayLend() {
		s.renderConfirmForSession(w, r, ls, rawName, http.StatusForbidden, "")
		return
	}
	var wasHandle string
	replace := false
	if si, err := s.reports.SignInOf(ls.machineID); err != nil {
		s.pageFailed(w, err)
		return
	} else if si != nil && si.AccountID != p.AccountID {
		if r.PostFormValue("replace_signin") != "yes" {
			s.renderConfirmForSession(w, r, ls, rawName, http.StatusUnprocessableEntity, fmt.Sprintf("Confirm replacing this Mac's current sign-in (@%s) with @%s.", si.Handle, p.Handle))
			return
		}
		replace, wasHandle = true, si.Handle
	}
	if free, err := s.reports.MachineKeyFree("", ls.machineID); err != nil {
		s.pageFailed(w, err)
		return
	} else if !free {
		msg := "This Mac's Machine key already belongs to another enrolled Mac in this lab."
		s.resolveSession(ls, api.LendStatus{ID: ls.id, Expires: ls.expires, State: api.LendStateRefused, Message: msg})
		s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Status: http.StatusConflict, Data: lendConfirmPage{Terms: terms, Refused: msg}})
		return
	}
	token, name, exp, err := s.makeLendToken(r, ls.model, rawName)
	if errors.Is(err, errAskerCut) {
		w.Header().Set("Location", "/sign-in")
		w.WriteHeader(http.StatusSeeOther)
		return
	}
	if err != nil {
		var no *refusal
		if errors.As(err, &no) {
			s.renderConfirmForSession(w, r, ls, rawName, no.code, no.msg)
			return
		}
		s.pageFailed(w, err)
		return
	}
	now := s.now()
	grant := lendGrant{
		Challenge: ls.challenge,
		PubKey:    ls.pubKey,
		MachineID: ls.machineID,
		AccountID: p.AccountID,
		Handle:    p.Handle,
		Replace:   replace,
		WasHandle: wasHandle,
		Expires:   exp,
	}
	tokHash := hashSecret(token)
	s.lendGrants.put(tokHash, grant, now)
	st := api.LendStatus{
		ID:          ls.id,
		Expires:     exp,
		State:       api.LendStateApproved,
		Name:        name,
		Token:       token,
		TermsSHA256: terms.SHA256,
		Handle:      p.Handle,
		Verified:    s.onMTeam(p.AccountID),
		Message:     fmt.Sprintf("Confirmed for %s as @%s.", name, p.Handle),
	}
	s.resolveSession(ls, st)
	claimed = false
	s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Data: lendConfirmPage{
		Terms:      terms,
		Name:       name,
		Done:       fmt.Sprintf("Confirmed for %s. Return to your terminal to enter your sudo password and finish setup.", name),
		MyMacsHref: myMacsPath(*p),
	}})
}

func (s *Server) pLendConfirmCancel(w http.ResponseWriter, r *http.Request) {
	ls := s.lendSessions.lookupCode(r.PostFormValue("code"), s.now())
	if ls != nil {
		s.resolveSession(ls, api.LendStatus{
			ID:      ls.id,
			Expires: ls.expires,
			State:   api.LendStateRefused,
			Message: "Cancelled in the browser. Nothing was changed.",
		})
	}
	s.render(w, r, "lend_confirm", web.Page{Title: "Confirm lending a Mac", Nav: "lend", Data: lendConfirmPage{
		Terms: s.termsText(),
		Done:  "Cancelled. Nothing was changed on the Mac.",
	}})
}

var reFallbackBoard = regexp.MustCompile(`^apple-[a-z0-9][a-z0-9-]{0,30}$`)

// isFallbackBoardModel reports whether id is a raw Apple Silicon board id
// fallback for a Mac whose board is not yet in catalogue.json.
func isFallbackBoardModel(id string) bool { return reFallbackBoard.MatchString(id) }

// lendModelForCompatible maps /proc/device-tree/compatible strings to a
// catalogue lendModel, or falls back to the raw Apple board id when the board
// is not in catalogue.json yet.
func lendModelForCompatible(compatible []string, portable bool) (lendModel, bool) {
	boards := lendBoardMap()
	var fallback string
	for _, c := range compatible {
		c = strings.TrimSpace(strings.ToLower(c))
		raw, ok := strings.CutPrefix(c, "apple,")
		if !ok || raw == "" {
			continue
		}
		if m, found := boards[raw]; found {
			return m, true
		}
		if fallback == "" && raw != "arm-platform" {
			clean := strings.Trim(reNameRun.ReplaceAllString(raw, "-"), "-")
			if clean != "" {
				if len(clean) > 25 {
					clean = strings.TrimRight(clean[:25], "-")
				}
				if clean != "" {
					fallback = clean
				}
			}
		}
	}
	if fallback != "" {
		return lendModel{ID: "apple-" + fallback, Name: "Apple Silicon Mac (apple," + fallback + ")", Portable: portable}, true
	}
	return lendModel{}, false
}

// verifyLendEnrollment checks an incoming hEnroll request against any
// `lab lend` grant on tokHash. If no grant exists and req.SignIn is nil, it
// returns (nil, "", nil) for ordinary `lab enroll` (Lab-owned Macs).
func (s *Server) verifyLendEnrollment(tokHash string, req api.EnrollRequest) (*lendGrant, string, error) {
	grant, ok := s.lendGrants.get(tokHash, s.now())
	if !ok {
		if req.SignIn != nil {
			return nil, "", refuse(http.StatusConflict, "This lab restarted before lending finished. Nothing was changed: run lab lend again.")
		}
		return nil, "", nil
	}
	if req.SignIn == nil {
		return nil, "", refuse(http.StatusForbidden, "This lend grant requires the Mac's Machine key signature.")
	}
	fields := strings.Fields(req.SignIn.PublicKey)
	if len(fields) != 2 || fields[0]+" "+fields[1] != grant.PubKey {
		return nil, "", refuse(http.StatusForbidden, "The Machine key that signed enrollment does not match the lend session.")
	}
	machineID, err := s.macSignIns.SignedChallenge(req.SignIn.PublicKey, grant.Challenge, req.SignIn.Signature)
	if err != nil {
		return nil, "", refuse(http.StatusForbidden, "The Mac's Machine key signature is not valid (%v).", err)
	}
	if machineID != grant.MachineID {
		return nil, "", refuse(http.StatusForbidden, "The Machine key that signed enrollment does not match the lend session.")
	}
	return &grant, machineID, nil
}

// precheckLendSignIn verifies that reports.db can accept machineID for grant
// BEFORE hEnroll saves the new device, keeping enrollment and Mac sign-in
// atomic. Caller holds s.forgetting.RLock() and s.handleChangeMu.Lock().
func (s *Server) precheckLendSignIn(grant *lendGrant, machineID string) error {
	if s.reports == nil || s.macSignIns == nil {
		return refuse(http.StatusServiceUnavailable, "This lab signs no Mac in yet: it was given no machine-id key.")
	}
	if s.asksToBeForgotten(grant.AccountID) {
		return refuse(http.StatusConflict, "You asked to be forgotten: you cannot lend a Mac.")
	}
	p, err := s.person(grant.AccountID)
	if err != nil || p.Blocked || !p.MayLend() {
		if err == nil && p.Blocked {
			return refuse(http.StatusForbidden, "%s", blockedSentence)
		}
		return refuse(http.StatusForbidden, "You no longer have leave to lend.")
	}
	if free, err := s.reports.MachineKeyFree("", machineID); err != nil {
		return err
	} else if !free {
		return refuse(http.StatusConflict, "This Mac's Machine key already belongs to another enrolled Mac in this lab.")
	}
	if si, err := s.reports.SignInOf(machineID); err != nil {
		return err
	} else if si != nil && si.AccountID != grant.AccountID && !grant.Replace {
		return refuse(http.StatusConflict, "This Mac is signed in as @%s. Confirm replacing it on /lend/confirm.", si.Handle)
	}
	return nil
}

// completeLendSignIn ties and signs in machineID for the newly enrolled Mac v
// after hEnroll commits the device row. Caller holds s.forgetting.RLock() and
// s.handleChangeMu.Lock().
func (s *Server) completeLendSignIn(v *dev, grant *lendGrant, machineID string) *api.MacHandle {
	key := s.macHandleKey(v)
	if key == "" {
		return nil
	}
	before, err := s.reports.MacHandleOf(key)
	if err != nil {
		s.log.Printf("lend sign-in of %s: %v", v.snapshot().Name, err)
		return nil
	}
	name := v.snapshot().Name
	if grant.WasHandle != "" {
		line := recordLine{
			At:      s.now(),
			ActorID: grant.AccountID,
			Actor:   grant.Handle,
			What:    fmt.Sprintf("signed %s in while lending, replacing its Mac handle @%s", name, grant.WasHandle),
		}
		if err := s.store.addRecord(line); err != nil {
			s.log.Printf("lend sign-in of %s: People record: %v", name, err)
		}
	}
	if _, err := s.macSignIns.SignInFromLab(key, machineID, grant.AccountID, grant.Handle, before); err != nil {
		s.log.Printf("lend sign-in of %s: %v", name, err)
		return s.macHandleOf(key)
	}
	return s.macHandleOf(key)
}
