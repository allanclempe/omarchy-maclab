package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/window"
)

// windowFromSite is a lent Mac whose Volunteer, Grace, changes its weekly
// window on My Macs.
type windowFromSite struct {
	l      *signInLab
	grace  *browser
	v      *dev
	secret string
}

func newWindowFromSite(t *testing.T) *windowFromSite {
	t.Helper()
	l, _ := lendLab(t)
	ravi := l.signedIn(maintainerID)
	ravi.did("/people/mark", "handle", "grace", "as", "invite")
	grace := l.signedIn(graceID)
	v, secret := grace.lent("shelf-mac")
	l.s.cancelJob(v.snapshot().FirstBaseline.Job, "")
	return &windowFromSite{l: l, grace: grace, v: v, secret: secret}
}

// holds is the Mac checking in with these weekly rules, set at rulesAt by
// its own clock; it answers what labd handed back for the Mac to take.
func (w *windowFromSite) holds(rulesAt time.Time, rules ...string) *api.WindowWanted {
	w.l.t.Helper()
	s := &window.Settings{Rules: []window.Rule{}, Zone: "UTC", RulesAt: rulesAt}
	for _, r := range rules {
		p, err := window.ParseRule(r)
		if err != nil {
			w.l.t.Fatal(err)
		}
		s.Rules = append(s.Rules, p)
	}
	rec := w.l.checkin(w.secret, api.Checkin{Window: s})
	var resp api.CheckinResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
		w.l.t.Fatalf("check-in: %d %s", rec.Code, rec.Body)
	}
	return resp.Window
}

func (w *windowFromSite) wanted() []string {
	w.l.t.Helper()
	d := w.v.snapshot()
	if d.WindowWanted == nil {
		return nil
	}
	out := []string{}
	for _, r := range d.WindowWanted.Rules {
		out = append(out, r.String())
	}
	return out
}

func (w *windowFromSite) card() string {
	w.l.t.Helper()
	return factsOf(w.l.t, w.grace.myMacs().sole(w.l.t, "#mac-shelf-mac"))
}

func rulesOf(ww *api.WindowWanted) string {
	if ww == nil {
		return "nothing"
	}
	var out []string
	for _, r := range ww.Rules {
		out = append(out, r.String())
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// The Mac's own Volunteer adds and removes weekly windows on My Macs, in
// the window syntax, always included. labd keeps what they want and hands
// it to the Mac at its next check-in; until the Mac holds it, the card says
// it is pending. The change is in the Mac's record and goes to the Lab
// group once, when it is made.
func TestTheVolunteerSetsTheWindowOnMyMacsAndTheMacTakesItAtItsNextCheckin(t *testing.T) {
	w := newWindowFromSite(t)
	at := "/my-macs/shelf-mac/window"
	id := w.v.snapshot().ID
	w.holds(time.Time{})

	w.grace.did(at, "days", "mon-fri", "from", "19:00", "to", "07:00")
	if got := w.wanted(); len(got) != 1 || got[0] != "mon-fri 19:00-07:00" {
		t.Fatalf("labd wants %v", got)
	}
	if card := w.card(); !strings.Contains(card, "mon-fri 19:00-07:00 pending until the Mac checks in") {
		t.Errorf("the card does not say the window waits for the Mac: %s", card)
	}
	if got := w.holds(time.Time{}); rulesOf(got) != "[mon-fri 19:00-07:00]" {
		t.Errorf("the check-in handed the Mac %s", rulesOf(got))
	}
	// The Mac took it: nothing waits, the card shows what the Mac holds.
	if got := w.holds(w.l.clock.Now(), "mon-fri 19:00-07:00"); got != nil {
		t.Errorf("after the Mac took it, labd still hands it %s", rulesOf(got))
	}
	if w.wanted() != nil {
		t.Errorf("labd still wants %v once the Mac holds it", w.wanted())
	}
	if card := w.card(); strings.Contains(card, "pending until the Mac checks in") || !strings.Contains(card, "Availability window mon-fri 19:00-07:00") {
		t.Errorf("the card once the Mac holds the window: %s", card)
	}

	// Always, then a remove: each from what the Mac holds or what waits.
	w.grace.did(at, "always", "yes")
	w.grace.did(at, "remove", "mon-fri 19:00-07:00")
	if got := w.wanted(); len(got) != 1 || got[0] != "always" {
		t.Fatalf("labd wants %v after always and a remove", got)
	}
	w.grace.refused("is not a day", at, "days", "funday", "from", "19:00", "to", "07:00")
	w.grace.refused("not one of this Mac's windows", at, "remove", "sat 10:00-12:00")
	w.grace.refused("already one of this Mac's windows", at, "days", "mon-sun", "from", "00:00", "to", "24:00")
	w.holds(w.l.clock.Now(), "always")
	// Removing the last window closes the Mac: it waits for nothing.
	w.grace.did(at, "remove", "always")
	if got := w.wanted(); got == nil || len(got) != 0 {
		t.Fatalf("labd wants %v after the last window went", got)
	}
	if got := w.holds(w.l.clock.Now(), "always"); got == nil || len(got.Rules) != 0 {
		t.Errorf("the check-in handed the Mac %s, want no windows", rulesOf(got))
	}
	w.holds(w.l.clock.Now())

	record, lines := macRecordOf(t, w.l.s, id), w.l.labLines()
	for _, want := range []string{
		"its Volunteer set its weekly Availability window on My Macs: mon-fri 19:00-07:00",
		"its Volunteer set its weekly Availability window on My Macs: mon-fri 19:00-07:00, always",
		"its Volunteer set its weekly Availability window on My Macs: always",
		"its Volunteer removed its weekly Availability window on My Macs",
	} {
		if !has(record, want) {
			t.Errorf("the Mac's record lacks %q:\n%s", want, strings.Join(record, "\n"))
		}
	}
	if has(record, "its Volunteer set its weekly Availability window: mon-fri 19:00-07:00") {
		t.Errorf("the Mac taking the site's window is a second event:\n%s", strings.Join(record, "\n"))
	}
	if n := strings.Count(strings.Join(lines, "\n"), "shelf-mac changed its weekly Availability window: mon-fri 19:00-07:00."); n != 1 {
		t.Errorf("the Lab group has the site's change %d times:\n%s", n, strings.Join(lines, "\n"))
	}
}

// Last change wins: a window set at the Mac after the one set on My Macs
// stands, and labd stops handing the site's to the Mac. One set at the Mac
// before it gives way.
func TestTheLastChangeOfTheWindowWinsBetweenTheMacAndMyMacs(t *testing.T) {
	w := newWindowFromSite(t)
	at := "/my-macs/shelf-mac/window"
	before := w.l.clock.Now()
	w.holds(before, "sat 10:00-12:00")
	w.l.clock.Advance(time.Minute)
	w.grace.did(at, "always", "yes")
	if got := w.holds(before, "sat 10:00-12:00"); rulesOf(got) != "[sat 10:00-12:00, always]" {
		t.Errorf("a Mac whose window is older than the site's was handed %s", rulesOf(got))
	}
	w.l.clock.Advance(time.Minute)
	if got := w.holds(w.l.clock.Now(), "sun 09:00-17:00"); got != nil {
		t.Errorf("a window set at the Mac after the site's was handed %s", rulesOf(got))
	}
	if w.wanted() != nil {
		t.Errorf("labd still wants %v after a later change at the Mac", w.wanted())
	}
	if d := w.v.snapshot(); d.Window == nil || d.Window.Schedule() != "sun 09:00-17:00" {
		t.Errorf("labd's copy of the window: %+v", d.Window)
	}
	if record := macRecordOf(t, w.l.s, w.v.snapshot().ID); !has(record, "its Volunteer set its weekly Availability window: sun 09:00-17:00") {
		t.Errorf("the Mac's own later change is not on its record:\n%s", strings.Join(record, "\n"))
	}
}

// Nobody but the Mac's own Volunteer widens its window from the site: not
// another Volunteer, not a Maintainer. Its Volunteer's Lab token may, on
// labd's API.
func TestOnlyTheMacsOwnVolunteerSetsItsWindowFromTheSite(t *testing.T) {
	w := newWindowFromSite(t)
	l := w.l
	at := "/my-macs/shelf-mac/window"
	l.signedIn(maintainerID).did("/people/mark", "handle", "edith", "as", "invite")
	for who, b := range map[string]*browser{"another Volunteer": l.signedIn(edithID), "a Maintainer": l.signedIn(maintainerID)} {
		if r := b.post(at, "always", "yes"); r.Code != http.StatusNotFound {
			t.Errorf("%s set the window of a Mac not theirs: %d", who, r.Code)
		}
	}
	post := func(token string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "http://"+labHost+"/api/devices/shelf-mac/window", strings.NewReader(string(b)))
		r = r.WithContext(onTunnel(r.Context()))
		r.RemoteAddr = "@"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("CF-Connecting-IP", "203.0.113.9")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		l.h.ServeHTTP(rec, r)
		return rec
	}
	ravis := l.signedIn(maintainerID).makeToken("ravi's", "30")
	if r := post(ravis, api.WindowChange{Add: "always"}); r.Code != http.StatusNotFound {
		t.Errorf("a Maintainer's Lab token set a Volunteer's window: %d %s", r.Code, r.Body)
	}
	if w.wanted() != nil {
		t.Fatalf("someone else's request changed the window: %v", w.wanted())
	}
	graces := w.grace.makeToken("grace's", "30")
	if r := post(graces, api.WindowChange{Add: "mon-fri 19:00-07:00"}); r.Code != http.StatusOK {
		t.Fatalf("the Volunteer's Lab token: %d %s", r.Code, r.Body)
	}
	if r := post(graces, api.WindowChange{Add: "funday 19:00-07:00"}); r.Code != http.StatusUnprocessableEntity {
		t.Errorf("a bad window on the API: %d %s", r.Code, r.Body)
	}
	if got := w.wanted(); len(got) != 1 || got[0] != "mon-fri 19:00-07:00" {
		t.Errorf("labd wants %v", got)
	}
}

// End to end, with lab-agent: a window set from the site reaches the Mac at
// its next check-in, which then enforces it itself, and labd waits for
// nothing more. A window then set at the Mac is the last change and stands.
func TestAWindowSetFromTheSiteReachesTheMacAndTheMacsOwnLaterOneStands(t *testing.T) {
	l, _, parked := windowLab(t, labConfig{lender: veraID})
	v := l.s.dev(l.name)
	if err := l.s.changeWindow(v, l.vera(), true, window.Always); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		out := l.mustVolunteer("window", "show")
		if strings.Contains(out, "always\n") && v.snapshot().WindowWanted == nil {
			if !strings.Contains(out, "Window: open always") || !strings.Contains(out, strings.Join(parked, " ")) {
				t.Errorf("the Mac after taking always:\n%s", out)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Mac never took the site's window:\n%s\nlabd wants %+v", out, v.snapshot().WindowWanted)
		}
		time.Sleep(50 * time.Millisecond)
	}
	l.removeWindow([]string{"always"})
	if d := v.snapshot(); d.WindowWanted != nil || strings.Contains(d.Window.Schedule(), "always") {
		t.Errorf("after the Mac removed always: wanted %+v, labd's copy %q", d.WindowWanted, d.Window.Schedule())
	}
}

// An Admin may override a Volunteer's Mac's Availability window (weekly
// schedule or site Pause) from the Mac's page or POST /api/devices/{name}/window;
// other Maintainers and Volunteers still cannot, and Lab-owned Macs have no
// window. Overrides are audited in the Mac's record, the Lab group and Agents.
func TestAdminOverridesVolunteerWindowFromMacPageAndAPI(t *testing.T) {
	w := newWindowFromSite(t)
	l := w.l
	owner := l.signedIn(ownerID)
	ravi := l.signedIn(maintainerID)
	macWindowPath := "/macs/shelf-mac/window"
	devID := w.v.snapshot().ID

	// Non-Admin Maintainer is refused on both the Mac page and the API.
	if r := ravi.post(macWindowPath, "device_id", devID, "always", "yes"); r.Code != http.StatusNotFound {
		t.Fatalf("non-Admin Maintainer posted %s: %d", macWindowPath, r.Code)
	}
	// Overview shows the availability editor to the Admin, not to a non-Admin Maintainer.
	if page := owner.macPage("shelf-mac", ""); !strings.Contains(page, `id="mac-shelf-mac-editor"`) {
		t.Fatalf("Admin Mac page lacks availability editor")
	}
	if page := ravi.macPage("shelf-mac", ""); strings.Contains(page, `id="mac-shelf-mac-editor"`) {
		t.Fatalf("non-Admin Maintainer Mac page shows availability editor")
	}

	// Stale or missing device_id on the Admin form is refused with 409.
	if r := owner.post(macWindowPath, "device_id", "d-wrong", "always", "yes", "replace", "yes"); r.Code != http.StatusConflict {
		t.Fatalf("stale device_id on %s: %d, want 409", macWindowPath, r.Code)
	}
	if r := owner.post(macWindowPath, "always", "yes", "replace", "yes"); r.Code != http.StatusConflict {
		t.Fatalf("missing device_id on %s: %d, want 409", macWindowPath, r.Code)
	}

	// Volunteer sets a narrower window first, then Admin atomically replaces it with always.
	if r := w.grace.post("/my-macs/shelf-mac/window", "days", "mon-fri", "from", "19:00", "to", "07:00"); r.Code != http.StatusSeeOther {
		t.Fatalf("Grace set window: %d %s", r.Code, r.Body)
	}
	if r := owner.post(macWindowPath, "device_id", devID, "always", "yes", "replace", "yes"); r.Code != http.StatusSeeOther {
		t.Fatalf("Admin replace with always on %s: %d %s", macWindowPath, r.Code, r.Body)
	}
	if got := w.wanted(); len(got) != 1 || got[0] != "always" {
		t.Fatalf("after Admin always replace: wanted %v", got)
	}
	if record := macRecordOf(t, l.s, devID); !has(record, "Admin @owner overrode its weekly Availability window: always") {
		t.Errorf("Mac record missing Admin override:\n%s", strings.Join(record, "\n"))
	}

	// Mac checks in and adopts the Admin's override.
	if got := w.holds(l.clock.Now(), "always"); got != nil {
		t.Errorf("labd still wants %v after Mac adopted always", rulesOf(got))
	}

	// Volunteer pauses on the site; Admin clears the site Pause via the Mac page.
	if r := w.grace.post("/my-macs/shelf-mac/pause", "sure", "yes"); r.Code != http.StatusSeeOther {
		t.Fatalf("Grace pause: %d %s", r.Code, r.Body)
	}
	if !w.v.paused() {
		t.Fatalf("Mac not paused after Volunteer site Pause")
	}
	if r := owner.post(macWindowPath, "device_id", devID, "resume", "yes"); r.Code != http.StatusSeeOther {
		t.Fatalf("Admin clear site Pause: %d %s", r.Code, r.Body)
	}
	if w.v.paused() {
		t.Fatalf("Mac still paused after Admin cleared site Pause")
	}
	if record := macRecordOf(t, l.s, devID); !has(record, "Admin @owner cleared its site Pause") {
		t.Errorf("Mac record missing Admin site Pause clear:\n%s", strings.Join(record, "\n"))
	}

	// Verify Signal lines were recorded for Agents.
	var agentLines []string
	rows, err := l.s.store.db.Query(`SELECT text FROM lines WHERE channel = 'agents' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var txt string
		if err := rows.Scan(&txt); err != nil {
			t.Fatal(err)
		}
		agentLines = append(agentLines, txt)
	}
	rows.Close()
	if !has(agentLines, "owner overrode the Availability window of shelf-mac: always.") {
		t.Errorf("Agents lines missing window override:\n%s", strings.Join(agentLines, "\n"))
	}
	if !has(agentLines, "owner cleared the site Pause of shelf-mac.") {
		t.Errorf("Agents lines missing site Pause clear:\n%s", strings.Join(agentLines, "\n"))
	}

	// Admin overrides via POST /api/devices/{name}/window with their Lab token.
	post := func(mac, token string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "http://"+labHost+"/api/devices/"+mac+"/window", strings.NewReader(string(b)))
		r = r.WithContext(onTunnel(r.Context()))
		r.RemoteAddr = "@"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("CF-Connecting-IP", "203.0.113.9")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		l.h.ServeHTTP(rec, r)
		return rec
	}
	owners := owner.makeToken("owner's", "30")
	graces := w.grace.makeToken("grace's", "30")
	// Volunteer API cannot replace the whole schedule (Admin-only on API).
	if r := post("shelf-mac", graces, api.WindowChange{Add: "mon-fri 19:00-07:00", Replace: true}); r.Code != http.StatusForbidden {
		t.Errorf("Volunteer API replace: %d, want 403", r.Code)
	}
	if r := post("shelf-mac", owners, api.WindowChange{Rules: []string{"mon-fri 19:00-07:00", "sat 09:00-17:00"}, Replace: true}); r.Code != http.StatusOK {
		t.Fatalf("Admin API multi-rule replace: %d %s", r.Code, r.Body)
	}
	if got := w.wanted(); len(got) != 2 || got[0] != "mon-fri 19:00-07:00" || got[1] != "sat 09:00-17:00" {
		t.Errorf("after Admin API multi-rule replace: wanted %v", got)
	}
	// Volunteer API cannot call resume (Admin-only on API); Admin API can.
	if r := w.grace.post("/my-macs/shelf-mac/pause", "sure", "yes"); r.Code != http.StatusSeeOther {
		t.Fatalf("Grace second pause: %d %s", r.Code, r.Body)
	}
	if r := post("shelf-mac", graces, api.WindowChange{Resume: true}); r.Code != http.StatusForbidden {
		t.Errorf("Volunteer API resume: %d, want 403", r.Code)
	}
	if r := post("shelf-mac", owners, api.WindowChange{Resume: true}); r.Code != http.StatusOK {
		t.Fatalf("Admin API resume: %d %s", r.Code, r.Body)
	}
	if w.v.paused() {
		t.Errorf("Mac still paused after Admin API resume")
	}

	// Admin override on Admin's own lent Mac still logs Admin attribution.
	ownDev, _ := owner.lent("owner-mac")
	l.s.cancelJob(ownDev.snapshot().FirstBaseline.Job, "")
	if r := owner.post("/macs/owner-mac/window", "device_id", ownDev.snapshot().ID, "always", "yes", "replace", "yes"); r.Code != http.StatusSeeOther {
		t.Fatalf("Admin override on own lent Mac: %d %s", r.Code, r.Body)
	}
	if record := macRecordOf(t, l.s, ownDev.snapshot().ID); !has(record, "Admin @owner overrode its weekly Availability window: always") {
		t.Errorf("Admin override on own lent Mac lost Admin attribution:\n%s", strings.Join(record, "\n"))
	}

	// Lab-owned Macs have no window and reject Admin window overrides on both page and API.
	l.lrMac("lab-m1", "j316s", nil)
	if r := owner.post("/macs/lab-m1/window", "device_id", l.s.dev("lab-m1").snapshot().ID, "always", "yes"); r.Code != http.StatusNotFound {
		t.Errorf("Admin window override on Lab-owned Mac page: %d", r.Code)
	}
	if r := post("lab-m1", owners, api.WindowChange{Add: "always"}); r.Code != http.StatusNotFound {
		t.Errorf("Admin window override on Lab-owned Mac API: %d", r.Code)
	}
}

// The unified Always / Custom / Closed availability editor works for both
// Admins on the Mac page and Volunteers on My Macs, and Always displays as
// "Always (24/7)" rather than a cutoff timestamp.
func TestUnifiedAvailabilityModeFormAndAlwaysDisplay(t *testing.T) {
	w := newWindowFromSite(t)
	l := w.l
	owner := l.signedIn(ownerID)
	devID := w.v.snapshot().ID

	// Admin sets Custom schedule with non-contiguous day pills (Mon-Wed + Fri).
	form := url.Values{
		"csrf_token": {owner.csrf()},
		"device_id":  {devID},
		"mode":       {"custom"},
		"day":        {"mon", "tue", "wed", "fri"},
		"from":       {"19:00"},
		"to":         {"07:00"},
	}
	if r := owner.write("POST", "/macs/shelf-mac/window", form.Encode(), "Content-Type", "application/x-www-form-urlencoded"); r.Code != http.StatusSeeOther {
		t.Fatalf("Admin custom mode: %d %s", r.Code, r.Body)
	}
	if got := w.wanted(); len(got) != 2 || got[0] != "mon-wed 19:00-07:00" || got[1] != "fri 19:00-07:00" {
		t.Fatalf("Admin custom mode wanted %v, want [mon-wed 19:00-07:00 fri 19:00-07:00]", got)
	}

	// Admin sets Always and Mac adopts it; Mac page displays "Always (24/7)".
	if r := owner.post("/macs/shelf-mac/window", "device_id", devID, "mode", "always"); r.Code != http.StatusSeeOther {
		t.Fatalf("Admin always mode: %d %s", r.Code, r.Body)
	}
	if got := w.holds(l.clock.Now(), "always"); got != nil {
		t.Fatalf("labd still wants %v after Mac adopted always", rulesOf(got))
	}
	if page := owner.macPage("shelf-mac", ""); !strings.Contains(page, "Always (24/7)") {
		t.Errorf("Mac page with always schedule does not show Always (24/7)")
	}

	// Volunteer sets Closed via mode=closed on My Macs (explicit empty WindowWanted).
	if r := w.grace.post("/my-macs/shelf-mac/window", "mode", "closed"); r.Code != http.StatusSeeOther {
		t.Fatalf("Volunteer closed mode: %d %s", r.Code, r.Body)
	}
	if d := w.v.snapshot(); d.WindowWanted == nil || len(d.WindowWanted.Rules) != 0 {
		t.Errorf("after Volunteer closed mode: WindowWanted = %+v, want non-nil empty rules", d.WindowWanted)
	}

	// Full-day custom window (00:00 to 00:00) round-trips as 00:00-24:00.
	satForm := url.Values{
		"csrf_token": {w.grace.csrf()},
		"mode":       {"custom"},
		"day":        {"sat"},
		"from":       {"00:00"},
		"to":         {"00:00"},
	}
	if r := w.grace.write("POST", "/my-macs/shelf-mac/window", satForm.Encode(), "Content-Type", "application/x-www-form-urlencoded"); r.Code != http.StatusSeeOther {
		t.Fatalf("Volunteer full-day custom mode: %d %s", r.Code, r.Body)
	}
	if got := w.wanted(); len(got) != 1 || got[0] != "sat 00:00-24:00" {
		t.Errorf("full-day custom mode wanted %v, want [sat 00:00-24:00]", got)
	}

	// Custom mode with no days or unknown day is refused with 422.
	if r := w.grace.post("/my-macs/shelf-mac/window", "mode", "custom", "from", "19:00", "to", "07:00"); r.Code != http.StatusUnprocessableEntity {
		t.Errorf("custom mode with no days: %d, want 422", r.Code)
	}
	if r := w.grace.post("/my-macs/shelf-mac/window", "mode", "custom", "day", "funday", "from", "19:00", "to", "07:00"); r.Code != http.StatusUnprocessableEntity {
		t.Errorf("custom mode with unknown day: %d, want 422", r.Code)
	}
}
