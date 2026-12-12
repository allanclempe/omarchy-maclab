package agent

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
)

func TestParseHyprMonitorsDPMS(t *testing.T) {
	for _, c := range []struct {
		name   string
		raw    string
		on, ok bool
	}{
		{"single on", `[{"name":"eDP-1","disabled":false,"dpmsStatus":true}]`, true, true},
		{"single off", `[{"name":"eDP-1","disabled":false,"dpmsStatus":false}]`, false, true},
		{"one on one off", `[{"name":"eDP-1","disabled":false,"dpmsStatus":false},{"name":"HDMI-A-1","disabled":false,"dpmsStatus":true}]`, true, true},
		{"disabled monitor ignored", `[{"name":"eDP-1","disabled":true,"dpmsStatus":true},{"name":"HDMI-A-1","disabled":false,"dpmsStatus":false}]`, false, true},
		{"all disabled", `[{"name":"eDP-1","disabled":true,"dpmsStatus":true}]`, false, false},
		{"empty", `[]`, false, false},
		{"invalid json", `not json`, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			on, ok := parseHyprMonitorsDPMS([]byte(c.raw))
			if on != c.on || ok != c.ok {
				t.Errorf("got (%v, %v), want (%v, %v)", on, ok, c.on, c.ok)
			}
		})
	}
}

func TestIsHumanInputDevice(t *testing.T) {
	mask := func(size int, bits ...int) []byte {
		b := make([]byte, size)
		for _, n := range bits {
			b[n/8] |= 1 << uint(n%8)
		}
		return b
	}
	if !isHumanInputDevice(mask(4, 0x02), nil, mask(4, 0x00, 0x01), nil) {
		t.Error("mouse (EV_REL REL_X/REL_Y) rejected")
	}
	if !isHumanInputDevice(mask(4, 0x01), mask(96, 1, 28, 30, 57), nil, nil) {
		t.Error("keyboard (EV_KEY A/Enter/Space) rejected")
	}
	if !isHumanInputDevice(mask(4, 0x01, 0x03), mask(96, 0x14a), nil, mask(8, 0x00, 0x01, 0x35)) {
		t.Error("trackpad/touchscreen (EV_ABS MT) rejected")
	}
	// Accelerometer / ambient light sensor: EV_ABS only, no BTN_TOUCH/MT_POSITION_X
	if isHumanInputDevice(mask(4, 0x03), mask(96), nil, mask(8, 0x00, 0x01)) {
		t.Error("sensor without touch/MT accepted")
	}
	// Audio jack / lid switch: EV_SW only
	if isHumanInputDevice(mask(4, 0x05), mask(96), nil, nil) {
		t.Error("switch device accepted")
	}
	// Power button only: EV_KEY KEY_POWER (116), no regular keys or mouse buttons
	if isHumanInputDevice(mask(4, 0x01), mask(96, 116), nil, nil) {
		t.Error("power-button-only device accepted")
	}
}

func TestNeedsDisplayForTest(t *testing.T) {
	cases := []struct {
		spec api.TestSpec
		want bool
	}{
		{api.TestSpec{Name: "gui-smoke", Builtin: "gui-smoke", GUI: true}, true},
		{api.TestSpec{Name: "bench", Builtin: "bench"}, true},
		{api.TestSpec{Name: "bench-ext", Builtin: "bench-extended"}, true},
		{api.TestSpec{Name: "omt", Builtin: "omarchy-m-test"}, true},
		{api.TestSpec{Name: "omt-skip", Builtin: "omarchy-m-test", SkipOnScreen: true}, false},
		{api.TestSpec{Name: "boot", Builtin: "boot-health"}, false},
		{api.TestSpec{Name: "suspend", Builtin: "suspend-devices"}, false},
		{api.TestSpec{Name: "script", Script: "abc"}, false},
		{api.TestSpec{Name: "gui-script", Script: "abc", GUI: true}, true},
	}
	for _, c := range cases {
		if got := needsDisplayForTest(c.spec); got != c.want {
			t.Errorf("%+v: got %v, want %v", c.spec, got, c.want)
		}
	}
}

func newDisplayAgent(t *testing.T, kind string, idleSec *int) (*Agent, *Sim, *FakeClock) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	clk := NewFakeClock(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	sim := NewSim(t.TempDir())
	sim.Clock = clk
	sim.EnableDisplay()
	cfg := &Config{
		Server:            srv.URL,
		DeviceID:          "d1",
		Name:              "m4-max",
		Secret:            "sec",
		WorkDir:           sim.WorkDir,
		Enrollment:        api.AgentEnrollment{Kind: kind},
		IdleDisplayOffSec: idleSec,
		Clock:             clk,
	}
	a := New(cfg, sim, log.New(io.Discard, "", 0))
	a.kind = kind
	a.initDisplay()
	return a, sim, clk
}

func TestDisplayIdleBlankAndInputWake(t *testing.T) {
	sec := 60
	a, sim, clk := newDisplayAgent(t, api.KindLabOwned, &sec)
	ctx := context.Background()

	// Still active before idle timeout.
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("display blanked immediately on start")
	}
	if h := a.displayHealth(); h == nil || !*h {
		t.Fatalf("health display_on=%v, want true", h)
	}

	// Advance past idle timeout -> display turns off.
	clk.Advance(61 * time.Second)
	a.displayStep(ctx, sim)
	if sim.DisplayOn() {
		t.Fatal("display did not turn off after idle timeout")
	}
	if h := a.displayHealth(); h == nil || *h {
		t.Fatalf("health display_on=%v, want false", h)
	}

	// Local mouse/keyboard activity wakes display and resets idle timer.
	sim.TriggerInput()
	a.onLocalInput()
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("display did not wake on local input")
	}
	clk.Advance(30 * time.Second)
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("display blanked before idle timeout after input")
	}

	// Blank again, then test safety-net wake when compositor didn't auto-wake.
	clk.Advance(35 * time.Second)
	a.displayStep(ctx, sim)
	if sim.DisplayOn() {
		t.Fatal("display did not blank again after idle timeout")
	}
	sim.SetDisplayAutoWake(false)
	a.onLocalInput()
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("safety-net wake did not turn display back on after local input")
	}
}

func TestDisplayHeadlessExecStaysOffAndVisualWakes(t *testing.T) {
	sec := 60
	a, sim, clk := newDisplayAgent(t, api.KindLabOwned, &sec)
	ctx := context.Background()

	// Blank the display first.
	clk.Advance(65 * time.Second)
	a.displayStep(ctx, sim)
	if sim.DisplayOn() {
		t.Fatal("expected display off")
	}

	// Headless exec (default auto) must leave display off.
	args, _ := json.Marshal(api.ExecArgs{Command: "uname -r"})
	if _, _, err := a.exec(ctx, api.Command{ID: "c1", Kind: api.CmdExec, Args: args}); err != nil {
		t.Fatalf("headless exec: %v", err)
	}
	if sim.DisplayOn() {
		t.Fatal("headless exec woke the display")
	}

	// Headless test (boot-health) must also leave display off.
	tArgs, _ := json.Marshal(api.TestSpec{Name: "boot-health", Builtin: "boot-health"})
	if _, _, err := a.exec(ctx, api.Command{ID: "c2", Kind: api.CmdRunTest, JobID: "j1", Args: tArgs}); err != nil {
		t.Fatalf("headless test: %v", err)
	}
	if sim.DisplayOn() {
		t.Fatal("headless boot-health test woke the display")
	}

	// Exec with display="on" wakes the display and keeps it on for the cooldown.
	onArgs, _ := json.Marshal(api.ExecArgs{Command: "hyprctl monitors", Display: api.DisplayOn})
	if _, _, err := a.exec(ctx, api.Command{ID: "c3", Kind: api.CmdExec, Args: onArgs}); err != nil {
		t.Fatalf("visual exec: %v", err)
	}
	if !sim.DisplayOn() {
		t.Fatal("exec with display=on did not wake the display")
	}

	// Exec with display="off" blanks it immediately.
	offArgs, _ := json.Marshal(api.ExecArgs{Command: "cat /sys/power", Display: api.DisplayOff})
	if _, _, err := a.exec(ctx, api.Command{ID: "c4", Kind: api.CmdExec, Args: offArgs}); err != nil {
		t.Fatalf("display=off exec: %v", err)
	}
	if sim.DisplayOn() {
		t.Fatal("exec with display=off did not turn display off")
	}

	// GUI test wakes the display automatically.
	guiArgs, _ := json.Marshal(api.TestSpec{Name: "gui-smoke", Builtin: "gui-smoke", GUI: true})
	if _, _, err := a.exec(ctx, api.Command{ID: "c5", Kind: api.CmdRunTest, JobID: "j2", Args: guiArgs}); err != nil {
		t.Fatalf("gui test: %v", err)
	}
	if !sim.DisplayOn() {
		t.Fatal("GUI test did not wake the display")
	}

	// After cooldown/timeout passes, it blanks again.
	clk.Advance(65 * time.Second)
	a.displayStep(ctx, sim)
	if sim.DisplayOn() {
		t.Fatal("display did not return to off after GUI test cooldown")
	}

	// Screenshot wakes the display before capture.
	if _, _, err := a.exec(ctx, api.Command{ID: "c6", Kind: api.CmdScreen}); err != nil {
		t.Fatalf("screenshot: %v", err)
	}
	if !sim.DisplayOn() {
		t.Fatal("screenshot did not wake the display")
	}
}

func TestDisplayHoldRevertsOnLeaseEndAndLabBootNeverBlanks(t *testing.T) {
	sec := 60
	a, sim, clk := newDisplayAgent(t, api.KindLabOwned, &sec)
	ctx := context.Background()

	// Explicit on override holds display past idle timeout.
	res, err := a.setDisplayMode(ctx, api.DisplayArgs{Mode: api.DisplayOn})
	if err != nil || res.Mode != api.DisplayOn || res.DisplayOn == nil || !*res.DisplayOn {
		t.Fatalf("setDisplayMode(on): %+v err=%v", res, err)
	}
	clk.Advance(10 * time.Minute)
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("explicit display=on did not hold display awake")
	}

	// When Lease ends (Held: true -> false), override reverts to auto and blanks.
	a.onHeldChanged(true, false)
	a.displayStep(ctx, sim)
	if sim.DisplayOn() {
		t.Fatal("display did not revert to idle blank after lease ended")
	}

	// Explicit off override is cancelled by local mouse/keyboard input.
	if _, err := a.setDisplayMode(ctx, api.DisplayArgs{Mode: api.DisplayOn}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.setDisplayMode(ctx, api.DisplayArgs{Mode: api.DisplayOff}); err != nil {
		t.Fatal(err)
	}
	if sim.DisplayOn() {
		t.Fatal("setDisplayMode(off) did not turn display off")
	}
	sim.TriggerInput()
	a.onLocalInput()
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("local input did not cancel display=off override")
	}

	// On a Lab boot, never auto-blank and refuse explicit display off.
	sim.mu.Lock()
	sim.cmdline = "root=UUID=sim rw " + labBootMarker + " maclab.job=j99"
	sim.mu.Unlock()
	clk.Advance(10 * time.Minute)
	a.displayStep(ctx, sim)
	if !sim.DisplayOn() {
		t.Fatal("display blanked during a Lab boot")
	}
	if _, err := a.setDisplayMode(ctx, api.DisplayArgs{Mode: api.DisplayOff}); err == nil || !strings.Contains(err.Error(), "Lab boot") {
		t.Fatalf("setDisplayMode(off) on Lab boot: err=%v, want Lab boot refusal", err)
	}
}

func TestDisplayDisabledOnVolunteerAndZeroConfig(t *testing.T) {
	sec := 30
	vAgent, vSim, vClk := newDisplayAgent(t, api.KindVolunteer, &sec)
	ctx := context.Background()

	vClk.Advance(10 * time.Minute)
	vAgent.displayStep(ctx, vSim)
	if !vSim.DisplayOn() {
		t.Fatal("Volunteer Mac display was blanked by lab-agent")
	}
	if _, err := vAgent.setDisplayMode(ctx, api.DisplayArgs{Mode: api.DisplayOff}); err == nil || !strings.Contains(err.Error(), "Volunteer") {
		t.Fatalf("Volunteer setDisplayMode: err=%v, want refusal", err)
	}

	// Zero timeout disables automatic idle blanking on Lab-owned Macs.
	zero := 0
	zAgent, zSim, zClk := newDisplayAgent(t, api.KindLabOwned, &zero)
	zClk.Advance(2 * time.Hour)
	zAgent.displayStep(ctx, zSim)
	if !zSim.DisplayOn() {
		t.Fatal("idle_display_off_sec=0 still blanked the display")
	}
}
