package server

import (
	"regexp"
	"strings"
	"testing"

	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/reports"
	"github.com/omacom/omarchy-maclab/internal/web"
)

var (
	reChipRow  = regexp.MustCompile(`<section class="chip-row" aria-label="([^"]+)">`)
	reSlotName = regexp.MustCompile(`<h3 class="chip-slot-title">([^<]+)</h3>`)
)

// chipRow is the markup of the page's row named name.
func chipRow(t *testing.T, page, name string) string {
	t.Helper()
	return part(t, page, `<section class="chip-row" aria-label="`+name+`">`, "</section>")
}

func matches(re *regexp.Regexp, s string) string {
	var out []string
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return strings.Join(out, ", ")
}

// Macs groups the fleet by Chip: a row per M generation that has a Mac,
// oldest first, with a slot per Chip; then the other Chips; then the Macs
// whose board the lab cannot tell.
func TestMacsGroupsTheFleetByChip(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("air", "j313", nil)
	l.lrMac("max", "j414c", nil)
	l.lrMac("neo", "j700", nil)
	l.lrMac("odd", "j999", nil)
	l.lrMac("blank", "", nil)
	grace, ravi := l.lrMember(lrGrace), l.lrMaintainer()

	page := grace.macsPage("")
	if got := matches(reChipRow, page); got != "M1, M2, Neo (A18 Pro), Board unknown" {
		t.Fatalf("the rows: %q", got)
	}
	m2 := chipRow(t, page, "M2")
	if got := matches(reSlotName, m2); got != "M2, M2 Pro, M2 Max" {
		t.Errorf("M2's slots: %q", got)
	}
	if strings.Count(m2, "No Mac yet") != 2 || strings.Count(m2, `href="/lend">Lend one</a>`) != 2 {
		t.Errorf("M2's empty slots for a member who may lend: %s", m2)
	}
	if !strings.Contains(m2, `id="mac-max"`) {
		t.Error("max is not in M2's row")
	}
	m1 := chipRow(t, page, "M1")
	if strings.Contains(m1, `chip-slot-none`) || strings.Count(m1, "No Mac yet") != 2 {
		t.Errorf("M1 has a board for each of its Chips: %s", m1)
	}
	unknown := chipRow(t, page, "Board unknown")
	if !strings.Contains(unknown, `id="mac-odd"`) || !strings.Contains(unknown, `id="mac-blank"`) || strings.Contains(unknown, "No Mac yet") {
		t.Errorf("the Macs whose board the lab cannot tell: %s", unknown)
	}
	if !strings.Contains(chipRow(t, page, "Neo (A18 Pro)"), `id="mac-neo"`) {
		t.Error("the Neo is not in its row")
	}

	// An Ultra with no Mac has no slot, whether Apple made it or not; one
	// with a Mac has.
	l.lrMac("m4", "j773g", nil)
	m4 := chipRow(t, grace.macsPage(""), "M4")
	if got := matches(reSlotName, m4); got != "M4, M4 Pro, M4 Max" || strings.Contains(m4, `chip-slot-none`) {
		t.Errorf("M4 has no Ultra: %q %s", got, m4)
	}
	l.lrMac("ultra", "j475d", nil)
	if got := matches(reSlotName, chipRow(t, grace.macsPage(""), "M2")); got != "M2, M2 Pro, M2 Max, M2 Ultra" {
		t.Errorf("M2's slots with an Ultra: %q", got)
	}

	// A Maintainer enrolls Lab-owned Macs, and lends from no empty slot.
	page = ravi.macsPage("")
	if strings.Contains(page, "Lend one") || strings.Contains(page, "Lend a Mac</a>") || !strings.Contains(page, "lab enroll &lt;name&gt;") {
		t.Errorf("a Maintainer's Macs: Lend one %v, Enroll %v", strings.Contains(page, "Lend one"), strings.Contains(page, "lab enroll"))
	}
	if page := grace.macsPage(""); strings.Contains(page, "lab enroll") || !strings.Contains(page, `href="/lend">Lend a Mac</a>`) {
		t.Error("a member is shown Enroll, or not Lend a Mac")
	}

	// Leased by me keeps only the slots and rows with a Mac.
	grace.mustLease("max", "grace@laptop", 0)
	leased := grace.macsPage("?show=leased")
	if got := matches(reChipRow, leased); got != "M2" {
		t.Errorf("Leased by me's rows: %q", got)
	}
	if got := matches(reSlotName, leased); got != "M2 Max" || strings.Contains(leased, "No Mac yet") {
		t.Errorf("Leased by me's slots: %q", got)
	}
}

// Each card shows its Mac's picture, from one copy of each on the page.
func TestMacsShowsAPictureOfEachMac(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("a", "j314s", nil)
	l.lrMac("b", "j314c", nil)
	l.lrMac("c", "j375d", nil)
	page := l.lrMember(lrGrace).macsPage("")
	rows, _ := macRows(page)
	for mac, picture := range map[string]string{"a": "pro-14", "b": "pro-14", "c": "studio"} {
		if !strings.Contains(rows[mac], `<use href="#macpic-`+picture+`">`) {
			t.Errorf("%s does not show %s", mac, picture)
		}
	}
	if strings.Count(page, `<symbol id="macpic-pro-14"`) != 1 || strings.Count(page, `<symbol id="macpic-studio"`) != 1 || strings.Contains(page, `<symbol id="macpic-imac"`) {
		t.Error("the page does not hold each picture it shows once, and only those")
	}
	if !strings.Contains(page, `<article class="mac-tile state-ready" id="mac-c">`) {
		t.Errorf("a card does not carry its state: %s", rows["c"])
	}
}

// A Mac named as its picture is still the one thing on the page with its
// card's id, so /macs#mac-NAME reaches the card.
func TestAMacNamedAsItsPictureKeepsItsCardsId(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("neo", "j700", nil)
	l.lrMac("studio", "j375d", nil)
	page := l.lrMember(lrGrace).macsPage("")
	seen := map[string]int{}
	for _, m := range regexp.MustCompile(`\bid="([^"]+)"`).FindAllStringSubmatch(page, -1) {
		seen[m[1]]++
	}
	for id, n := range seen {
		if n > 1 {
			t.Errorf("id %q is on the page %d times", id, n)
		}
	}
	for _, mac := range []string{"neo", "studio"} {
		if !strings.Contains(page, `<article class="mac-tile state-ready" id="mac-`+mac+`">`) {
			t.Errorf("no card with id mac-%s", mac)
		}
	}
}

// Every picture a board can get is one the site has.
func TestEveryPictureIsOnTheSite(t *testing.T) {
	for _, id := range reports.Pictures {
		if !strings.Contains(string(web.MacPics([]string{id})), `<symbol id="macpic-`+id+`"`) {
			t.Errorf("no picture %s", id)
		}
	}
}

// menuLinks are a card's menu's links, by their words.
func menuLinks(t *testing.T, row string) string {
	t.Helper()
	var out []string
	for _, m := range regexp.MustCompile(`(?s)<a href="[^"]*">(.*?)</a>`).FindAllStringSubmatch(part(t, row, `<div class="mac-menu-list">`, "</details>"), -1) {
		out = append(out, m[1])
	}
	return strings.Join(out, ", ")
}

// A card's menu links to the Mac's page, and to Live for who may watch the
// Mac: a Maintainer, or the M team member who holds its Lease.
func TestAMacsMenuLinksToItsPage(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("m1-pro", "j316s", nil)
	grace, linus, ravi := l.lrMember(lrGrace), l.lrMember(lrLinus), l.lrMaintainer()
	grace.mustLease("m1-pro", "grace@laptop", 0)
	for who, want := range map[*browser]string{
		grace: "Open its page, Live: screen and logs, Records",
		linus: "Open its page, Records",
		ravi:  "Open its page, Live: screen and logs, Records",
	} {
		rows, _ := macRows(who.macsPage(""))
		if got := menuLinks(t, rows["m1-pro"]); got != want {
			t.Errorf("menu links %q, want %q", got, want)
		}
	}
}

// A Mac running a job offers no Lease, on its card or its page, saying why;
// its Lease holder still renews and releases.
func TestAMacRunningAJobOffersNoLease(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("busy", "j316s", func(d *api.Device) { d.State, d.ActiveJob = api.StateBusy, "j-busy" })
	l.lrMac("held", "j314s", nil)
	grace, ravi := l.lrMember(lrGrace), l.lrMaintainer()
	const why = "running a job; it takes a Lease once the job ends"
	for who, b := range map[string]*browser{"a member": grace, "a Maintainer": ravi} {
		rows, _ := macRows(b.macsPage(""))
		card := rows["busy"]
		if strings.Contains(card, `action="/macs/busy/lease"`) || !strings.Contains(card, `<span class="mac-menu-off">Lease<span class="mac-menu-why">`+why+`</span>`) {
			t.Errorf("%s's card of a Mac running a job: %s", who, card)
		}
		if got := rowText(part(t, card, `<span class="mac-tile-lease">`, "</span></span>")); got != why {
			t.Errorf("%s's card says of its Lease %q", who, got)
		}
		page := b.macPage("busy", "")
		if strings.Contains(page, `action="/macs/busy/lease"`) || !strings.Contains(page, "It takes no Lease from you: "+why+".") {
			t.Errorf("%s's page of a Mac running a job offers a Lease, or says no why", who)
		}
	}
	if page := grace.macPage("busy", "live"); strings.Contains(page, `action="/macs/busy/lease"`) || !strings.Contains(page, "It takes none now: "+why+".") {
		t.Error("Live of a Mac running a job offers a member a Lease, or says no why")
	}

	grace.mustLease("held", "grace@laptop", 0)
	v := l.s.dev("held")
	v.mu.Lock()
	v.d.State, v.d.ActiveJob = api.StateBusy, "j-held"
	v.mu.Unlock()
	rows, _ := macRows(grace.macsPage(""))
	if !strings.Contains(rows["held"], `action="/macs/held/renew"`) || !strings.Contains(rows["held"], `action="/macs/held/release"`) {
		t.Errorf("the Lease holder of a Mac running their job cannot renew or release: %s", rows["held"])
	}
}

// A card's menu cancels the Mac's job for who may: a Maintainer, or the M
// team member who asked for it.
func TestAMacsMenuCancelsItsJob(t *testing.T) {
	l := leaseLab(t)
	l.lrMac("busy", "j316s", func(d *api.Device) { d.State, d.ActiveJob = api.StateBusy, "j-busy" })
	j := &api.Job{ID: "j-busy", Spec: api.JobSpec{Device: "busy"}, State: api.JobTesting, Maintainer: "grace", AccountID: lrGrace, Created: l.s.now(), Updated: l.s.now()}
	if err := l.s.store.saveJob(j); err != nil {
		t.Fatal(err)
	}
	grace, linus, ravi := l.lrMember(lrGrace), l.lrMember(lrLinus), l.lrMaintainer()
	for who, want := range map[*browser]bool{grace: true, linus: false, ravi: true} {
		rows, _ := macRows(who.macsPage(""))
		got := strings.Contains(rows["busy"], `action="/jobs/j-busy/cancel"`) && strings.Contains(rows["busy"], `data-sentence="`+cancelSentence(j)+`"`)
		if got != want {
			t.Errorf("Cancel its job offered: %v, want %v", got, want)
		}
	}
}
