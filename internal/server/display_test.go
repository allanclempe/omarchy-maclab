package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/omacom/omarchy-maclab/internal/api"
)

func TestDisplayEndpointAndExecDisplayHint(t *testing.T) {
	wallClock(t)
	l := newLab(t, true)
	l.sim.EnableDisplay()
	l.baseline()

	grace := l.member("grace")
	ada := testMaintainer{Name: harnessMaintainer, Token: harnessToken}

	// Invalid mode rejected with 400.
	if r, body := l.as(ada.Token, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: "dim"}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid display mode: %s %s", r.Status, body)
	}

	// M team member needs their own Lease for lab display.
	if r, body := l.as(grace.Token, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: api.DisplayOff}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("unleased M team member set display: %s %s", r.Status, body)
	}

	// Maintainer can turn display off on a free Lab-owned Mac.
	r, body := l.as(ada.Token, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: api.DisplayOff})
	var dr api.DisplayResult
	if json.Unmarshal([]byte(body), &dr); r.StatusCode != 200 || dr.Mode != api.DisplayOff || dr.DisplayOn == nil || *dr.DisplayOn {
		t.Fatalf("maintainer display off: %s %s", r.Status, body)
	}
	if l.sim.DisplayOn() {
		t.Fatal("sim display stayed on after display off")
	}

	// Grace leases the Mac: default headless exec leaves display off.
	l.leaseAs(grace, 0)
	if r, body := l.as(grace.Token, "POST", "/api/devices/"+l.name+"/exec", api.ExecArgs{Command: "uname -r"}); r.StatusCode != 200 {
		t.Fatalf("headless exec: %s %s", r.Status, body)
	}
	if l.sim.DisplayOn() {
		t.Fatal("headless exec woke display")
	}

	// Invalid display hint on exec rejected with 400.
	if r, body := l.as(grace.Token, "POST", "/api/devices/"+l.name+"/exec", api.ExecArgs{Command: "uname -r", Display: "bright"}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid exec display: %s %s", r.Status, body)
	}

	// Maintainer cannot toggle display while Grace holds the Lease.
	if r, body := l.as(ada.Token, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: api.DisplayOn}); r.StatusCode != http.StatusConflict {
		t.Fatalf("maintainer changed display under grace's lease: %s %s", r.Status, body)
	}

	// Exec with display="on" wakes the display.
	if r, body := l.as(grace.Token, "POST", "/api/devices/"+l.name+"/exec", api.ExecArgs{Command: "hyprctl monitors", Display: api.DisplayOn}); r.StatusCode != 200 {
		t.Fatalf("visual exec: %s %s", r.Status, body)
	}
	if !l.sim.DisplayOn() {
		t.Fatal("exec with display=on did not wake display")
	}

	// Grace can explicitly switch display back to auto.
	r, body = l.as(grace.Token, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: api.DisplayAuto})
	if json.Unmarshal([]byte(body), &dr); r.StatusCode != 200 || dr.Mode != api.DisplayAuto || dr.DisplayOn == nil || !*dr.DisplayOn {
		t.Fatalf("grace display auto: %s %s", r.Status, body)
	}
}

func TestDisplayRefusedOnVolunteerMac(t *testing.T) {
	wallClock(t)
	l := newLabWith(t, labConfig{volunteer: true})
	l.sim.EnableDisplay()

	r, body := l.as(harnessToken, "POST", "/api/devices/"+l.name+"/display", api.DisplayArgs{Mode: api.DisplayOff})
	if r.StatusCode != http.StatusConflict || !strings.Contains(body, "Volunteer") {
		t.Fatalf("volunteer display off: %s %s, want 409 naming Volunteer", r.Status, body)
	}
}
