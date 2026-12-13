package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omacom/omarchy-maclab/internal/agent"
	"github.com/omacom/omarchy-maclab/internal/agent/tests/bench/sets"
	"github.com/omacom/omarchy-maclab/internal/api"
	"github.com/omacom/omarchy-maclab/internal/perf"
)

// candidateKernel is the release the simulated Mac boots for a set whose
// linux-aurora is a repo item at that version.
const candidateKernel = "7.3.0.aurora1-1"

// compareLab is a lab with a baselined Mac sighted on a controller, a set
// "7.3" of a repo kernel and an uploaded Mesa, and benchmark results that
// differ by the kernel the side runs: A (known-good) and B (the set's).
var compareKnobs sync.Once

func compareLab(t *testing.T, mod func(*labConfig)) (*lab, string) {
	t.Helper()
	compareKnobs.Do(func() { compareConfirmGrace, compareCheckEvery = 2*time.Second, 200*time.Millisecond })
	c := labConfig{oob: true}
	if mod != nil {
		mod(&c)
	}
	l := newLabWith(t, c)
	l.sim.SetBenchAnswer(func(_ int64, metric string) (float64, string) {
		_, kernel, _ := l.sim.Identity()
		return simBench(kernel, metric)
	})
	l.sim.TestFiles = func(test, kernel string) map[string][]byte {
		switch {
		case strings.HasSuffix(test, "-facts"):
			units := []string{}
			if kernel == candidateKernel {
				units = []string{"bluetooth.service"}
			}
			b, _ := json.Marshal(map[string]any{"gpu_firmware": "asahi: firmware version 13.5 on " + kernel, "sio": "sio: version 2",
				"thunderbolt": "2 devices: hub, dock", "failed_units": units, "boot_time": "Startup finished in 9.1s"})
			return map[string][]byte{"facts.json": b}
		}
		return nil
	}
	l.baseline()
	mesa := l.artifact("mesa-aurora package")
	code, _, body := l.set(harnessToken, api.SetRequest{Name: "7.3", Items: []api.SetItem{
		{Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel},
		{Package: "mesa-aurora", Source: api.SetFile, Ref: mesa, Version: "25.3.0-1"},
	}}, "/api/sets")
	if code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	return l, mesa
}

// simBench is what the simulated bench runner measures of bench-1's Quick
// list on the kernel: on the candidate kernel Speedometer is 25% faster
// (beyond its 3%), CoreMark 4% (within its 5%), MotionMark 4% slower (beyond
// its 3%), idle power 10% lower and boot time 10% longer (lower is better
// for both); STREAM fell back on it, and the Neural engine has no driver on
// either.
func simBench(kernel, metric string) (float64, string) {
	cand := kernel == candidateKernel
	pick := func(a, b float64) (float64, string) {
		if cand {
			return b, ""
		}
		return a, ""
	}
	switch metric {
	case "speedometer":
		return pick(20, 25)
	case "coremark-single":
		return pick(100, 104)
	case "motionmark":
		return pick(1000, 960)
	case "power-idle":
		return pick(10, 9)
	case "boot-time":
		return pick(10, 11)
	case "stream-triad":
		if cand {
			return 0, perf.FellBack
		}
		return 100, ""
	case "neural-engine-mobilenet-v1":
		return 0, perf.NoDriver
	}
	return 100, ""
}

func (l *lab) compare(token string, req api.CompareRequest) (int, *api.Job, string) {
	l.t.Helper()
	if req.Mac == "" {
		req.Mac = l.name
	}
	r, body := l.as(token, "POST", "/api/compares", req)
	if r.StatusCode != 200 {
		return r.StatusCode, nil, body
	}
	var j api.Job
	if err := json.Unmarshal([]byte(body), &j); err != nil {
		l.t.Fatalf("%s: %v", body, err)
	}
	return 200, &j, body
}

func (l *lab) mustCompare(req api.CompareRequest) *api.Job {
	l.t.Helper()
	code, j, body := l.compare(harnessToken, req)
	if code != 200 {
		l.t.Fatalf("compare: %d %s", code, body)
	}
	return l.wait(j.ID, 90*time.Second)
}

func rowOf(t *testing.T, res *api.CompareResult, name string) api.CompareRow {
	t.Helper()
	for _, r := range res.Rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row %s in %+v", name, res.Rows)
	return api.CompareRow{}
}

func near(p *float64, want float64) bool { return p != nil && math.Abs(*p-want) < 0.01 }

// A Compare of the Mac's own system against a set benchmarks and checks the
// known-good system as A, boots the set as a Candidate boot for B, and
// reports each benchmark's change against the Mac's noise, omarchy-m-test's
// checks that regressed or were fixed, and each side's facts.
func TestCompareCurrentAgainstASet(t *testing.T) {
	l, mesa := compareLab(t, nil)
	l.sim.SetCandidateBehavior("7.3", "omt-regress")
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
	l.expect(j, api.OutcomePass)
	res := j.Result.Compare
	if res == nil || len(res.Sides) != 2 {
		t.Fatalf("report %+v", res)
	}
	a, b := res.Side(api.SideA), res.Side(api.SideB)
	if a.Boot != "known-good" || a.Kernel != agent.SimKnownGood || a.Set != api.CompareCurrent || len(a.Packages) != 0 {
		t.Errorf("A: %+v", a)
	}
	if b.Boot != api.CandidateConfirmed || b.Kernel != candidateKernel || b.Set != "7.3" {
		t.Errorf("B: %+v", b)
	}
	if len(b.Packages) != 2 || b.Packages[1].SHA256 != mesa || b.Packages[0].Name != "linux-aurora" || b.Packages[0].SHA256 == "" || !strings.HasPrefix(b.Packages[0].URL, "/") {
		t.Errorf("B's files: %+v", b.Packages)
	}
	if !strings.Contains(a.GPUFirmware, "13.5") || a.SIO != "sio: version 2" || a.Thunderbolt != "2 devices: hub, dock" || len(a.FailedUnits) != 0 {
		t.Errorf("A's facts: %+v", a)
	}
	if !slices.Equal(b.FailedUnits, []string{"bluetooth.service"}) {
		t.Errorf("B's failed units: %v", b.FailedUnits)
	}

	if j.Spec.Compare.Bench != testSet || res.Bench != testSet {
		t.Errorf("the job's Benchmark set: %q, the report's %q", j.Spec.Compare.Bench, res.Bench)
	}
	set, _ := sets.Load(testSet)
	var ids []string
	for _, r := range res.Rows {
		ids = append(ids, r.Name)
	}
	var quick []string
	for _, m := range set.List(sets.Quick) {
		quick = append(quick, m.ID)
	}
	if !slices.Equal(ids, quick) {
		t.Errorf("rows %v, want bench-1's Quick list %v", ids, quick)
	}
	sp := rowOf(t, res, "speedometer")
	if !near(sp.A, 20) || !near(sp.B, 25) || !near(sp.Delta, 25) || sp.Verdict != api.VerdictBetter || sp.Tolerance != 3 {
		t.Errorf("Speedometer: %+v", sp)
	}
	if c := rowOf(t, res, "coremark-single"); !near(c.Delta, 4) || c.Verdict != api.VerdictNoChange || c.Tolerance != 5 {
		t.Errorf("CoreMark, within its tolerance: %+v", c)
	}
	if m := rowOf(t, res, "motionmark"); !near(m.Delta, -4) || m.Verdict != api.VerdictWorse || m.Tolerance != 3 {
		t.Errorf("MotionMark, beyond its tolerance: %+v", m)
	}
	if p := rowOf(t, res, "power-idle"); !near(p.Delta, -10) || p.Verdict != api.VerdictBetter || p.HigherIsBetter {
		t.Errorf("idle power, lower is better: %+v", p)
	}
	if bt := rowOf(t, res, "boot-time"); !near(bt.Delta, 10) || bt.Verdict != api.VerdictWorse {
		t.Errorf("boot time, lower is better: %+v", bt)
	}
	if st := rowOf(t, res, "stream-triad"); st.Verdict != api.VerdictNotCompared || st.Delta != nil || !near(st.A, 100) || st.Note != "B: "+perf.FellBack {
		t.Errorf("a benchmark that fell back on B: %+v", st)
	}
	if ne := rowOf(t, res, "neural-engine-mobilenet-v1"); ne.Verdict != api.VerdictNotCompared || ne.Note != "A: no_driver; B: no_driver" {
		t.Errorf("a benchmark with no driver: %+v", ne)
	}
	tests := l.sim.BenchRuns()
	var omarchy []string
	for _, m := range set.List(sets.Quick) {
		if m.Omarchy != nil {
			omarchy = append(omarchy, m.ID)
		}
	}
	if len(tests) != 2 || !slices.Equal(tests[0], omarchy) || !slices.Equal(tests[1], omarchy) {
		t.Errorf("each side ran %v, want bench-1's Quick list on Omarchy %v", tests, omarchy)
	}
	for _, tr := range j.Result.Tests {
		if strings.HasSuffix(tr.Name, "-bench") && (tr.Bench != nil || tr.Error != "") {
			t.Errorf("%s uploaded to a Performance run or failed: %+v", tr.Name, tr)
		}
	}

	var wifi *api.CompareCheck
	for i, c := range res.Checks {
		if c.ID == "wifi.connected" {
			wifi = &res.Checks[i]
		}
	}
	if wifi == nil || wifi.A != "pass" || wifi.B != "fail" || wifi.Change != api.CheckRegressed || res.Regressed != 1 {
		t.Errorf("omarchy-m-test: %+v (%d regressed)", res.Checks, res.Regressed)
	}
	// The Candidate boot's root holds no /.snapshots subvolume: the lab's
	// doing, not the set's.
	seen := 0
	for _, c := range res.Checks {
		if c.ID == "system.snapshots" || c.ID == "boot.chain" {
			seen++
		}
		if (c.ID == "system.snapshots" || c.ID == "boot.chain") && (c.A != "pass" || c.B != "fail" || c.Change != api.CheckNotCompared || !strings.Contains(c.Note, "Candidate boot")) {
			t.Errorf("%s: %+v", c.ID, c)
		}
	}
	if seen != 2 {
		t.Errorf("system.snapshots and boot.chain: %d of 2 in %+v", seen, res.Checks)
	}

	ops := strings.Join(l.sim.CandidateOps(), ", ")
	for _, want := range []string{"resolve linux-aurora=" + candidateKernel, "stage 7.3", "check", "cleanup"} {
		if !strings.Contains(ops, want) {
			t.Errorf("candidate ops %q lack %q", ops, want)
		}
	}
	// The Lease the Compare took ends as the job frees the Mac.
	d := l.waitDevice(func(d api.Device) bool { return d.State == api.StateReady && d.Lease == nil })
	if d.Kernel != agent.SimKnownGood || d.Health.JobTag != "" {
		t.Errorf("after the Compare the Mac is on %s (job tag %q)", d.Kernel, d.Health.JobTag)
	}
}

// The Lease a Compare took ends before the Mac is ready again: nobody sees
// a ready Mac still under it, however long labd takes after freeing it.
func TestACompareEndsItsLeaseBeforeTheMacIsReady(t *testing.T) {
	l, _ := compareLab(t, nil)
	v := l.s.dev("sim-mac")
	seen := make(chan api.Device, 1)
	v.mu.Lock()
	v.afterFree = func() {
		seen <- v.snapshot()
		time.Sleep(300 * time.Millisecond)
	}
	v.mu.Unlock()
	l.expect(l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"}), api.OutcomePass)
	select {
	case d := <-seen:
		if d.State == api.StateReady && d.Lease != nil {
			t.Errorf("the Mac was ready under the Compare's Lease: %+v", d.Lease)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the job never freed the Mac")
	}
}

// A Compare is private to Maintainers until one publishes it: the M team
// sees neither the job nor its page, nor does anyone its public page.
// Published, its report has a public page.
func TestACompareIsPrivateUntilPublished(t *testing.T) {
	l, _ := compareLab(t, nil)
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
	l.expect(j, api.OutcomePass)
	m := l.member("grace")
	if r, _ := l.as(m.Token, "GET", "/api/jobs/"+j.ID, nil); r.StatusCode != 404 {
		t.Errorf("an M team member reads an unpublished Compare: %s", r.Status)
	}
	if r, _ := l.as("", "GET", "/compares/"+j.ID, nil); r.StatusCode != 404 {
		t.Errorf("the public page of an unpublished Compare: %s", r.Status)
	}
	if r, body := l.as(m.Token, "POST", "/api/compares/"+j.ID+"/publish", nil); r.StatusCode != 403 {
		t.Errorf("an M team member publishes: %s %s", r.Status, body)
	}
	r, body := l.as(harnessToken, "POST", "/api/compares/"+j.ID+"/publish", nil)
	if r.StatusCode != 200 {
		t.Fatalf("publish: %s %s", r.Status, body)
	}
	got, _ := l.s.store.job(j.ID)
	if got.Result.Compare.Published == nil || got.Result.Compare.PublishedBy != harnessMaintainer {
		t.Errorf("published: %+v", got.Result.Compare)
	}
	if r, _ := l.as(m.Token, "GET", "/api/jobs/"+j.ID, nil); r.StatusCode != 200 {
		t.Errorf("an M team member reads a published Compare: %s", r.Status)
	}
	r, page := l.as("", "GET", "/compares/"+j.ID, nil)
	if r.StatusCode != 200 || !strings.Contains(page, "speedometer") || !strings.Contains(page, "25.0%") || !strings.Contains(page, "better") {
		t.Errorf("public page: %s\n%s", r.Status, page)
	}
}

// A set that does not boot to a confirmed desktop is "boot failed": the Mac
// comes back on its known-good system, the candidate's journal is read back
// and kept, the candidate is removed, and the report has A alone.
func TestACandidateThatIsNotConfirmedIsBootFailed(t *testing.T) {
	l, _ := compareLab(t, nil)
	l.sim.SetCandidateBehavior("7.3", "unconfirmed")
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
	l.expect(j, api.OutcomeBootFailed)
	b := j.Result.Compare.Side(api.SideB)
	if b.Boot != api.CandidateBootFailed || !strings.Contains(b.Journal, "gdm: no session") || len(b.Bench) != 0 {
		t.Errorf("B: %+v", b)
	}
	if a := j.Result.Compare.Side(api.SideA); len(a.Bench) == 0 {
		t.Errorf("A ran no benchmarks: %+v", a)
	}
	ops := l.sim.CandidateOps()
	if !slices.Contains(ops, "result") || ops[len(ops)-1] != "cleanup" {
		t.Errorf("candidate ops %v", ops)
	}
	if b, err := os.ReadFile(filepath.Join(l.s.jobDir(j.ID), "candidate-b", "journal.txt")); err != nil || !strings.Contains(string(b), "gdm: no session") {
		t.Errorf("the candidate's journal is not kept with the job: %q %v", b, err)
	}
	if sp := rowOf(t, j.Result.Compare, "speedometer"); sp.Verdict != api.VerdictNotCompared || sp.B != nil || sp.Note != "B did not run it" {
		t.Errorf("a row with no B: %+v", sp)
	}
	d := l.waitDevice(func(d api.Device) bool { return d.State == api.StateReady })
	if d.Kernel != agent.SimKnownGood {
		t.Errorf("the Mac is on %s", d.Kernel)
	}
}

// A candidate that never ran (the Mac booted another entry) is said to be
// not booted, not to have missed its confirmation.
func TestACandidateThatNeverRanIsNotBooted(t *testing.T) {
	l, _ := compareLab(t, nil)
	l.sim.SetCandidateBehavior("7.3", "skipped")
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
	l.expect(j, api.OutcomeBootFailed)
	b := j.Result.Compare.Side(api.SideB)
	if b.Boot != api.CandidateNotBooted || !strings.Contains(b.Error, "the candidate entry was not booted") || strings.Contains(b.Error, "in time") {
		t.Errorf("B: %+v", b)
	}
	if !strings.Contains(j.Summary, "the candidate entry was not booted") {
		t.Errorf("summary %q", j.Summary)
	}
	d := l.waitDevice(func(d api.Device) bool { return d.State == api.StateReady })
	if d.Kernel != agent.SimKnownGood {
		t.Errorf("the Mac is on %s", d.Kernel)
	}
}

// Both sides can be sets: A is then a Candidate boot too.
func TestCompareTwoSets(t *testing.T) {
	l, _ := compareLab(t, nil)
	if code, _, body := l.set(harnessToken, api.SetRequest{Name: "7.2", Items: []api.SetItem{
		{Package: "mesa-aurora", Source: api.SetRepo, Ref: "25.2.0-1"},
	}}, "/api/sets"); code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	j := l.mustCompare(api.CompareRequest{Before: "7.2", After: "7.3"})
	l.expect(j, api.OutcomePass)
	a := j.Result.Compare.Side(api.SideA)
	if a.Boot != api.CandidateConfirmed || a.Set != "7.2" || a.Kernel != agent.SimKnownGood || len(a.Packages) != 1 {
		t.Errorf("A: %+v", a)
	}
	n := 0
	for _, op := range l.sim.CandidateOps() {
		if strings.HasPrefix(op, "stage ") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("staged %d candidates: %v", n, l.sim.CandidateOps())
	}
}

// What cannot run is refused before anything is queued.
func TestCompareRefusals(t *testing.T) {
	l, _ := compareLab(t, nil)
	m := l.member("grace")
	l.doneBuild("b-kern", "", api.BuildFile{Name: "Image.tar", SHA256: l.artifact("krel=7.3.0-k"), Size: 9})
	if code, _, body := l.set(harnessToken, api.SetRequest{Name: "kernel-only", Items: []api.SetItem{{Package: "linux-aurora", Source: api.SetBuild, Ref: "b-kern"}}}, "/api/sets"); code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	for _, c := range []struct {
		token string
		req   api.CompareRequest
		code  int
		says  string
	}{
		{m.Token, api.CompareRequest{Before: "current", After: "7.3"}, 403, "needs a Maintainer"},
		{harnessToken, api.CompareRequest{Before: "current", After: "nope"}, 404, "no package set"},
		{harnessToken, api.CompareRequest{Before: "current", After: "current"}, 400, "--after"},
		{harnessToken, api.CompareRequest{Before: "current", After: "7.3", Tier: "huge"}, 400, "tier"},
		{harnessToken, api.CompareRequest{Before: "current", After: "kernel-only"}, 400, "lab package"},
		{harnessToken, api.CompareRequest{Before: "current", After: "7.3", MacOS: true}, 409, "lab macos enroll"},
		{harnessToken, api.CompareRequest{Mac: "nowhere", Before: "current", After: "7.3"}, 404, "nowhere"},
		{harnessToken, api.CompareRequest{Before: "current", After: "7.3", Bench: "bench-999"}, 400, "--bench"},
	} {
		code, _, body := l.compare(c.token, c.req)
		if code != c.code || !strings.Contains(body, c.says) {
			t.Errorf("%+v: %d %s, want %d saying %q", c.req, code, body, c.code, c.says)
		}
	}
}

// --hands pauses the Compare on B's candidate boot for a person, until they
// press Done (or run lab compare done).
// A Compare runs the Benchmark set it names, one on trial too, kept in the
// job as the set it runs on both sides.
func TestACompareRunsTheSetItNamesOnTrialToo(t *testing.T) {
	all, err := sets.All()
	if err != nil {
		t.Fatal(err)
	}
	named := all[0].Name
	sets.Trial[named] = true
	t.Cleanup(func() { delete(sets.Trial, named) })
	l, _ := compareLab(t, nil)
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3", Bench: named})
	if j.Spec.Compare.Bench != named {
		t.Fatalf("the job's Benchmark set %q, want %q", j.Spec.Compare.Bench, named)
	}
	for _, side := range []string{api.SideA, api.SideB} {
		ran := false
		for _, ts := range compareTests(side, j.Spec.Compare, false) {
			if ts.Bench != nil {
				ran = true
				if ts.Bench.Set != named {
					t.Errorf("%s runs %q, want %q", ts.Name, ts.Bench.Set, named)
				}
			}
		}
		if !ran {
			t.Errorf("side %s runs no benchmark", side)
		}
	}
	l.expect(j, api.OutcomePass)
	if res := j.Result.Compare; res == nil || res.Bench != named {
		t.Errorf("the report's Benchmark set: %+v, want %q", res, named)
	}
}

func TestCompareWaitsForHandsUntilDone(t *testing.T) {
	l, _ := compareLab(t, nil)
	code, j, body := l.compare(harnessToken, api.CompareRequest{Before: api.CompareCurrent, After: "7.3", Hands: true})
	if code != 200 {
		t.Fatalf("compare: %d %s", code, body)
	}
	l.waitJob(j.ID, func(j *api.Job) bool {
		return j.Result.Compare != nil && j.Result.Compare.Hands != nil && j.Result.Compare.Hands.Waiting
	})
	if d := l.s.dev(l.name).snapshot(); d.Kernel != candidateKernel {
		t.Errorf("waiting for hands on %s, not the candidate", d.Kernel)
	}
	if got := l.s.handsWaiting(l.s.dev(l.name)); got != j.ID {
		t.Errorf("the Mac's page shows Done for %q, want %s", got, j.ID)
	}
	if l.s.mayHands(Person{Handle: "vera", AccountID: 77}, j) {
		t.Errorf("a person who neither maintains nor lends the Mac may press Done")
	}
	if r, body := l.as(harnessToken, "POST", "/api/compares/"+j.ID+"/done", nil); r.StatusCode != 200 {
		t.Fatalf("done: %s %s", r.Status, body)
	}
	done := l.wait(j.ID, 60*time.Second)
	l.expect(done, api.OutcomePass)
	h := done.Result.Compare.Hands
	if h == nil || h.Waiting || h.Done == nil || h.By != harnessMaintainer {
		t.Errorf("hands: %+v", h)
	}
}

// --macos with no macOS result kept boots macOS once for the Mac's macOS
// run of the job's set: its values sit beside A's by metric id, compared
// against A by the metric's tolerance, "API differs" marked and compared.
func TestCompareWithMacOS(t *testing.T) {
	l, _ := compareLab(t, nil)
	macOSResultSet(t, l)
	secret := enrollRunner(t, l)
	// An Attended Mac: the scheduler waits for a person, and the Compare
	// takes the run it queued.
	reportBuild(t, l, secret, testMacOSVersion, testMacOSBuild)
	l.sim.MacOSFor = 2 * time.Second
	l.sim.InMacOS = func() {
		run := pollAs(t, l, secret, bootHash(9), l.s.now(), "")
		if run == nil {
			t.Error("the lab's boot was handed no run")
			return
		}
		up := macOSUpload(t, perf.Succeeded, map[string]float64{"speedometer": 30, "coremark-single": 102, "decode-h264-1080p": 150})
		up["entries"] = append(up["entries"].([]map[string]any), perfEntry(t, "motionmark", 0, perf.NoBuild))
		if r, body := l.as(secret, "POST", fmt.Sprintf("/api/macos/runner/performance/%d/results", run.PerfRun), up); r.StatusCode != 200 {
			t.Errorf("results: %d %s", r.StatusCode, body)
		}
	}
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3", MacOS: true})
	l.expect(j, api.OutcomePass)
	res := j.Result.Compare
	if m := res.Side(api.SideMacOS); m == nil || m.Boot != api.MacOSDone || len(m.Bench) != 4 {
		t.Fatalf("macOS: %+v", m)
	}
	if sp := rowOf(t, res, "speedometer"); !near(sp.MacOS, 30) || !near(sp.MacOSDelta, 50) || sp.MacOSVerdict != api.VerdictBetter || sp.MacOSNote != "" {
		t.Errorf("Speedometer in macOS: %+v", sp)
	}
	if c := rowOf(t, res, "coremark-single"); !near(c.MacOSDelta, 2) || c.MacOSVerdict != api.VerdictNoChange {
		t.Errorf("CoreMark in macOS: %+v", c)
	}
	set, _ := sets.Load(testSet)
	dm, _ := set.Metric("decode-h264-1080p")
	if d := rowOf(t, res, "decode-h264-1080p"); !near(d.MacOSDelta, 50) || d.MacOSVerdict != api.VerdictBetter ||
		d.MacOSNote != "API differs: "+dm.Omarchy.API+" on Omarchy, VideoToolbox on macOS" {
		t.Errorf("H.264 decode in macOS: %+v", d)
	}
	if m := rowOf(t, res, "motionmark"); m.MacOS != nil || m.MacOSVerdict != api.VerdictNotCompared || m.MacOSNote != perf.NoBuild {
		t.Errorf("MotionMark in macOS: %+v", m)
	}
	if p := rowOf(t, res, "power-idle"); p.MacOSVerdict != api.VerdictNotCompared || p.MacOSNote != "macOS did not run it" {
		t.Errorf("idle power in macOS: %+v", p)
	}
	if b := rowOf(t, res, "boot-time"); b.MacOSVerdict != "" || b.MacOS != nil {
		t.Errorf("boot time, Omarchy only, in macOS: %+v", b)
	}
	l.waitDevice(func(d api.Device) bool { return d.State == api.StateReady && d.Kernel == agent.SimKnownGood })
}

// A Compare of a set other than the current one, such as a set on trial,
// sets aside the Mac's queued macOS run of the current set, which no job
// has taken, and runs its own: the macOS side is the named set's, and the
// run set aside is cancelled, no try, for the scheduler to queue again.
func TestACompareOfAnotherSetSetsAsideAQueuedMacOSRun(t *testing.T) {
	const named = "bench-1"
	if testSet == named {
		t.Skip("the current set is bench-1")
	}
	l, _ := compareLab(t, nil)
	macOSResultSet(t, l)
	trial, err := sets.Load(named)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range trial.FilesFor(sets.MacOS, trial.List(sets.Full)) {
		if f.Pinned() {
			p := l.s.artifactPath(f.SHA256)
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(f.ID), 0o644)
		}
	}
	secret := enrollRunner(t, l)
	reportBuild(t, l, secret, testMacOSVersion, testMacOSBuild)
	queued := l.s.macOS().run(l.name)
	if queued == nil || queued.State != api.MacOSQueued || queued.Set != testSet {
		t.Fatalf("the scheduler's run of the current set: %+v", queued)
	}
	l.sim.MacOSFor = 2 * time.Second
	l.sim.InMacOS = func() {
		run := pollAs(t, l, secret, bootHash(9), l.s.now(), "")
		if run == nil || run.Set != named {
			t.Errorf("the lab's boot was handed %+v, want a run of %s", run, named)
			return
		}
		m, _ := trial.Metric("coremark-single")
		e := map[string]any{"set": named, "metric": m.ID, "category": m.Category, "version": m.Version,
			"value": 101.0, "unit": m.Unit, "higher_is_better": true, "spread": 0.5, "seconds": 30.0, "cool_down": 5.0, "reason": nil}
		up := map[string]any{"entries": []map[string]any{e}, "state": perf.Succeeded}
		if r, body := l.as(secret, "POST", fmt.Sprintf("/api/macos/runner/performance/%d/results", run.PerfRun), up); r.StatusCode != 200 {
			t.Errorf("results: %d %s", r.StatusCode, body)
		}
	}
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3", MacOS: true, Bench: named})
	l.expect(j, api.OutcomePass)
	if m := j.Result.Compare.Side(api.SideMacOS); m == nil || m.Boot != api.MacOSDone || len(m.Bench) != 1 {
		t.Fatalf("macOS: %+v", m)
	}
	if c := rowOf(t, j.Result.Compare, "coremark-single"); !near(c.MacOS, 101) {
		t.Errorf("CoreMark in macOS: %+v", c)
	}
	if r := l.perfRunOf(queued.PerfRun); r.State != perf.Cancelled || r.Set != testSet {
		t.Errorf("the attempt set aside: %+v", r)
	}
	enrollment, _ := l.s.enrollmentOf(l.name)
	if n, err := l.s.store.macOSTries(l.name, enrollment, testSet, testMacOSBuild); err != nil || n != 0 {
		t.Errorf("the run set aside counts as %d tries (%v), want none", n, err)
	}
	// The current set's run waits for the Mac's next Omarchy side: none
	// is queued after the Compare, one is once an Omarchy side ends.
	if run, err := l.s.queueMacOSSide(l.name); err != nil || run != nil {
		t.Errorf("queued again before an Omarchy side: %+v %v", run, err)
	}
	side, err := l.s.store.openPerfRun(perf.Run{Mac: l.name, Enrollment: enrollment, Set: testSet, Side: perf.SideOmarchy, Release: "7.3", List: sets.Quick}, l.s.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.s.store.endPerfRun(side.ID, perf.Failed, l.s.now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if run, err := l.s.queueMacOSSide(l.name); err != nil || run == nil || run.Set != testSet {
		t.Errorf("after an Omarchy side: %+v %v, want a run of %s", run, err, testSet)
	}
}

// A change within the metric's tolerance in the set is no change; beyond
// it, better or worse by the set's direction, lower better where it says
// so: the direction is the set's, whatever a side's entry says.
func TestCompareVerdictsByTheSetsTolerance(t *testing.T) {
	set := &sets.Set{Name: "bench-9", N: 9, Metrics: []sets.Metric{
		{ID: "cpu", Unit: "score", Direction: "higher", Tolerance: 2, List: sets.Quick, Omarchy: &sets.Side{}, MacOS: &sets.Side{}},
		{ID: "watts", Unit: "W", Direction: "lower", Tolerance: 5, List: sets.Quick, Omarchy: &sets.Side{}, MacOS: &sets.Side{}},
		{ID: "gpu", Unit: "score", Direction: "higher", Tolerance: 3, List: sets.Full, Omarchy: &sets.Side{}},
	}}
	v := func(f float64) *float64 { return &f }
	side := func(name string, vals map[string]float64) *api.CompareSide {
		s := &api.CompareSide{Side: name}
		for id, x := range vals {
			s.Bench = append(s.Bench, api.BenchResult{Name: id, Value: v(x), HigherIsBetter: true})
		}
		return s
	}
	for _, c := range []struct {
		metric string
		a, b   float64
		want   string
	}{
		{"cpu", 100, 102, api.VerdictNoChange},
		{"cpu", 100, 98, api.VerdictNoChange},
		{"cpu", 100, 103, api.VerdictBetter},
		{"cpu", 100, 97, api.VerdictWorse},
		{"watts", 10, 10.5, api.VerdictNoChange},
		{"watts", 10, 9, api.VerdictBetter},
		{"watts", 10, 11, api.VerdictWorse},
	} {
		rows := compareRows(set, sets.Quick, side("A", map[string]float64{c.metric: c.a}), side("B", map[string]float64{c.metric: c.b}), nil)
		var r *api.CompareRow
		for i := range rows {
			if rows[i].Name == c.metric {
				r = &rows[i]
			}
		}
		if len(rows) != 2 || r == nil {
			t.Fatalf("rows %+v, want the Quick list's two", rows)
		}
		if r.Verdict != c.want || r.Delta == nil || r.Tolerance != set.Metrics[slices.IndexFunc(set.Metrics, func(m sets.Metric) bool { return m.ID == c.metric })].Tolerance {
			t.Errorf("%s %v→%v: %+v, want %s", c.metric, c.a, c.b, r, c.want)
		}
	}
	if _, got := verdict(0, 5, true, 2); got != api.VerdictNotCompared {
		t.Errorf("against 0: %s", got)
	}
}

// A metric a side did not run, or ran with a reason code, is not compared,
// with the reason.
func TestCompareRowsNotComparedSayWhy(t *testing.T) {
	set, err := sets.Load(testSet)
	if err != nil {
		t.Fatal(err)
	}
	v := func(f float64) *float64 { return &f }
	a := &api.CompareSide{Side: api.SideA, Bench: []api.BenchResult{
		{Name: "speedometer", Value: v(20)}, {Name: "motionmark", Value: v(1000)}, {Name: "stream-triad", Note: perf.DiskTooFull},
	}}
	b := &api.CompareSide{Side: api.SideB, Bench: []api.BenchResult{
		{Name: "speedometer", Note: perf.SoftwareRenderer}, {Name: "stream-triad", Value: v(90)},
	}}
	rows := compareRows(set, sets.Quick, a, b, nil)
	byID := map[string]api.CompareRow{}
	for _, r := range rows {
		byID[r.Name] = r
		if r.Verdict != api.VerdictNotCompared || r.Delta != nil || r.MacOSVerdict != "" {
			t.Errorf("%s: %+v", r.Name, r)
		}
	}
	for id, want := range map[string]string{
		"speedometer":     "B: software_renderer",
		"motionmark":      "B did not run it",
		"stream-triad":    "A: disk_too_full",
		"coremark-single": "A did not run it; B did not run it",
	} {
		if byID[id].Note != want {
			t.Errorf("%s: note %q, want %q", id, byID[id].Note, want)
		}
	}
}

var _ = http.StatusOK

// A set that changes the boot loader is refused at once on a Mac with no
// Sighting, before side A runs: a boot loader is swapped only on a cabled
// Mac. A set at the Mac's own m1n1 (a captured one) changes nothing.
func TestABootLoaderSetNeedsASightingFromTheStart(t *testing.T) {
	l, _ := compareLab(t, func(c *labConfig) { c.oob = false })
	l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
	for _, s := range []api.SetRequest{
		{Name: "new-m1n1", Items: []api.SetItem{{Package: "m1n1-aurora", Source: api.SetRepo, Ref: "1.6.0-1"}}},
		{Name: "own-m1n1", Items: []api.SetItem{{Package: "m1n1-aurora", Source: api.SetRepo, Ref: "1.5.2-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}}},
	} {
		if code, _, body := l.set(harnessToken, s, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
	}
	for _, req := range []api.CompareRequest{{Before: "current", After: "new-m1n1"}, {Before: "new-m1n1", After: "7.3"}} {
		code, _, body := l.compare(harnessToken, req)
		if code != 409 || !strings.Contains(body, "set new-m1n1 changes the boot loader (m1n1-aurora 1.6.0-1)") || !strings.Contains(body, "no Sighting") {
			t.Errorf("%+v: %d %s", req, code, body)
		}
	}
	if code, _, body := l.compare(harnessToken, api.CompareRequest{Before: "current", After: "own-m1n1"}); code != 200 {
		t.Errorf("a set at the Mac's own m1n1: %d %s", code, body)
	}
}

func TestAnAuraBootLoaderSetRequiresASightingAndIsAcceptedWithOne(t *testing.T) {
	lNoOOB, _ := compareLab(t, func(c *labConfig) { c.oob = false })
	lNoOOB.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
	if code, _, body := lNoOOB.set(harnessToken, api.SetRequest{
		Name:  "new-aura",
		Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}},
	}, "/api/sets"); code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	if code, _, body := lNoOOB.compare(harnessToken, api.CompareRequest{Before: "current", After: "new-aura"}); code != 409 ||
		!strings.Contains(body, "set new-aura changes the boot loader (aura 1.0.0b20-1)") || !strings.Contains(body, "no Sighting") {
		t.Fatalf("without sighting: %d %s", code, body)
	}

	lSighted, _ := compareLab(t, nil)
	lSighted.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
	if code, _, body := lSighted.set(harnessToken, api.SetRequest{
		Name:  "new-aura",
		Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
	}, "/api/sets"); code != 200 {
		t.Fatalf("set: %d %s", code, body)
	}
	if code, _, body := lSighted.compare(harnessToken, api.CompareRequest{Before: "current", After: "new-aura"}); code != 200 {
		t.Fatalf("with sighting: %d %s", code, body)
	}
}

func TestCompareFailsWhenBootLoaderRestoreFails(t *testing.T) {
	t.Run("after confirmed boot", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.SetCandidateCleanupErr(errors.New("putting the known-good boot-ctxr.bin back: EIO"))
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		l.expect(j, api.OutcomeInfra)
		if !strings.Contains(j.Summary, "restoring the boot loader") || !strings.Contains(j.Summary, "boot-ctxr.bin") {
			t.Fatalf("summary = %q, want boot-loader restore failure details", j.Summary)
		}
		v := l.s.dev(d.Name)
		v.mu.Lock()
		dirty := v.dirty
		pending := v.d.PendingCandidateJob
		v.mu.Unlock()
		if !dirty || pending != j.ID {
			t.Fatalf("dirty=%v pendingCandidateJob=%q, want true and %q while restore is outstanding", dirty, pending, j.ID)
		}

		// A subsequent job must fail before executing while prior boot-loader restore is still failing.
		next := l.run(api.JobSpec{Kernel: l.artifact("krel=7.2-review behavior=ok")})
		l.expect(next, api.OutcomeInfra)
		if !strings.Contains(next.Summary, j.ID) || !strings.Contains(next.Summary, "boot-ctxr.bin") {
			t.Fatalf("next job summary = %q, want prior candidate %s restore error", next.Summary, j.ID)
		}
		if next.Result.BootKernel == "7.2-review" {
			t.Fatalf("next job booted 7.2-review despite failing prior boot-loader restore")
		}
		v.mu.Lock()
		dirty, pending = v.dirty, v.d.PendingCandidateJob
		v.mu.Unlock()
		if !dirty || pending != j.ID {
			t.Fatalf("after blocked next job: dirty=%v pending=%q, want true and %q", dirty, pending, j.ID)
		}

		// Pending candidate owner and dirty flag survive a labd restart against the same DataDir.
		cfg := l.s.cfg
		restartDir := t.TempDir()
		if err := os.CopyFS(restartDir, os.DirFS(cfg.DataDir)); err != nil {
			t.Fatal(err)
		}
		cfg.DataDir = restartDir
		rctx, rcancel := context.WithCancel(context.Background())
		again, err := New(rctx, cfg, quietLog())
		if err != nil {
			rcancel()
			t.Fatal(err)
		}
		t.Cleanup(func() {
			rcancel()
			waitServer(t, again)
		})
		rv := again.dev(d.Name)
		if rv == nil {
			t.Fatalf("device %s missing after labd restart", d.Name)
		}
		rv.mu.Lock()
		rdirty, rpending := rv.dirty, rv.d.PendingCandidateJob
		rv.mu.Unlock()
		if !rdirty || rpending != j.ID {
			t.Fatalf("after labd restart: dirty=%v pendingCandidateJob=%q, want true and %q", rdirty, rpending, j.ID)
		}
	})

	t.Run("idle sweep keeps Mac dirty until pending candidate_cleanup succeeds", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.SetCandidateCleanupErr(errors.New("putting the known-good boot-ctxr.bin back: EIO"))
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		l.expect(j, api.OutcomeInfra)
		countCleanups := func() int {
			n := 0
			for _, op := range l.sim.CandidateOps() {
				if op == "cleanup" {
					n++
				}
			}
			return n
		}
		beforeSweep := countCleanups()
		// Wait for an idle sweep while the restore fault is still active.
		deadline := time.Now().Add(15 * time.Second)
		for countCleanups() <= beforeSweep && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if countCleanups() <= beforeSweep {
			t.Fatalf("idle sweep did not retry candidate_cleanup (count stayed %d)", beforeSweep)
		}
		v := l.s.dev(d.Name)
		// Wait for idle sweep to finish generic cleanup too.
		deadline = time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			v.mu.Lock()
			cleaning := v.cleaning
			v.mu.Unlock()
			if !cleaning {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		v.mu.Lock()
		dirty, pending := v.dirty, v.d.PendingCandidateJob
		v.mu.Unlock()
		if !dirty || pending != j.ID {
			t.Fatalf("idle sweep cleared dirty=%v pending=%q despite persistent restore EIO", dirty, pending)
		}
		// Now clear the restore fault and let the next idle sweep succeed.
		l.sim.SetCandidateCleanupErr(nil)
		deadline = time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			v.mu.Lock()
			dirty, pending = v.dirty, v.d.PendingCandidateJob
			v.mu.Unlock()
			if !dirty && pending == "" {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if dirty || pending != "" {
			t.Fatalf("idle sweep did not clear dirty=%v pending=%q after restore recovered", dirty, pending)
		}
	})

	t.Run("transient boot-loader restore failure retries in finalizer", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.SetCandidateCleanupErrTimes(1, errors.New("putting the known-good boot-ctxr.bin back: transient EIO"))
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		l.expect(j, api.OutcomeInfra)
		ops := l.sim.CandidateOps()
		cleanups := 0
		for _, op := range ops {
			if op == "cleanup" {
				cleanups++
			}
		}
		if cleanups < 2 {
			t.Fatalf("transient restore failure made only %d candidate_cleanup attempt(s) (%v), want finalizer retry", cleanups, ops)
		}
		v := l.s.dev(d.Name)
		v.mu.Lock()
		dirty := v.dirty
		v.mu.Unlock()
		if dirty {
			t.Fatal("device remained dirty after finalizer retry succeeded")
		}
	})

	t.Run("after boot_once failure", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.FailArm(func(int) (bool, error) { return false, errors.New("efivars busy") })
		l.sim.SetCandidateCleanupErr(errors.New("putting the known-good boot-ctxr.bin back: EIO"))
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		l.expect(j, api.OutcomeInfra)
		if !strings.Contains(j.Summary, "efivars busy") || !strings.Contains(j.Summary, "boot-ctxr.bin") {
			t.Fatalf("summary = %q, want both arming failure and boot-loader restore failure", j.Summary)
		}
	})

	t.Run("partial stage failure followed by cleanup failure surfaces infra_error", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		l.sim.SetCandidateBehavior("7.3", "stage-partial-fail")
		l.sim.SetCandidateCleanupErr(errors.New("putting the known-good boot-ctxr.bin back: EIO"))
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
		l.expect(j, api.OutcomeInfra)
		if !strings.Contains(j.Summary, "partial boot-loader swap failed") || !strings.Contains(j.Summary, "boot-ctxr.bin") {
			t.Fatalf("summary = %q, want both partial stage failure and cleanup failure", j.Summary)
		}
	})

	t.Run("cancel during confirmed candidate test preserves infra_error on boot-loader restore failure", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		inTest := make(chan struct{})
		releaseTest := make(chan struct{})
		l.sim.TestFiles = func(test, kernel string) map[string][]byte {
			if test == "b-facts" {
				close(inTest)
				<-releaseTest
			}
			return nil
		}
		l.sim.SetCandidateCleanupErr(errors.New("putting the known-good boot-ctxr.bin back: EIO"))
		code, queued, body := l.compare(harnessToken, api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		if code != 200 {
			t.Fatalf("compare: %d %s", code, body)
		}
		<-inTest
		if r, cbody := l.get("POST", "/api/jobs/"+queued.ID+"/cancel"); r.StatusCode != 200 {
			close(releaseTest)
			t.Fatalf("cancel: %s %s", r.Status, cbody)
		}
		close(releaseTest)
		j := l.wait(queued.ID, 60*time.Second)
		l.expect(j, api.OutcomeInfra)
		if !strings.Contains(j.Summary, "boot-ctxr.bin") {
			t.Fatalf("summary = %q, want boot-ctxr.bin restore failure preserved over cancel", j.Summary)
		}
	})

	t.Run("cancel during candidate reboot still runs candidate_cleanup on known-good", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		// The candidate reboot stays down until labd has taken the cancel
		// and waits for that boot before restoring.
		release := l.sim.HoldBoots()
		defer release()
		code, queued, body := l.compare(harnessToken, api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		if code != 200 {
			t.Fatalf("compare: %d %s", code, body)
		}
		l.cancelWhen(queued.ID, "one-shot armed, rebooting into the candidate")
		l.logged(queued.ID, "to finish rebooting before restoring")
		release()
		j := l.wait(queued.ID, 60*time.Second)
		l.expect(j, api.OutcomeCanceled)
		ops := l.sim.CandidateOps()
		idx := slices.Index(ops, "stage new-aura")
		if idx < 0 || !slices.Contains(ops[idx+1:], "cleanup") {
			t.Fatalf("cancel during candidate reboot skipped candidate_cleanup: ops=%v", ops)
		}
		if n := l.sim.CandidateCleanupsOnCandidate(); n != 0 {
			t.Fatalf("candidate_cleanup ran %d times on candidate boot, want 0", n)
		}
	})

	t.Run("cancel during candidate_check defers candidate_cleanup until known-good boot", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.SetCandidateBehavior("new-aura", "unconfirmed")
		code, queued, body := l.compare(harnessToken, api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		if code != 200 {
			t.Fatalf("compare: %d %s", code, body)
		}
		l.cancelWhen(queued.ID, "checking the candidate")
		j := l.wait(queued.ID, 60*time.Second)
		l.expect(j, api.OutcomeCanceled)
		ops := l.sim.CandidateOps()
		idx := slices.Index(ops, "stage new-aura")
		if idx < 0 || !slices.Contains(ops[idx+1:], "cleanup") {
			t.Fatalf("cancel during candidate_check skipped candidate_cleanup on known-good: ops=%v", ops)
		}
		if n := l.sim.CandidateCleanupsOnCandidate(); n != 0 {
			t.Fatalf("candidate_cleanup ran %d times on candidate boot, want 0", n)
		}
	})

	t.Run("cancel during candidate reboot still runs candidate_cleanup when generic cleanup fails", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		// The candidate reboot stays down until labd has taken the cancel
		// and waits for that boot before restoring.
		release := l.sim.HoldBoots()
		defer release()
		l.sim.SetCleanupErr(errors.New("mesa cleanup failed"))
		code, queued, body := l.compare(harnessToken, api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		if code != 200 {
			t.Fatalf("compare: %d %s", code, body)
		}
		l.cancelWhen(queued.ID, "one-shot armed, rebooting into the candidate")
		l.logged(queued.ID, "to finish rebooting before restoring")
		release()
		j := l.wait(queued.ID, 60*time.Second)
		l.expect(j, api.OutcomeInfra)
		ops := l.sim.CandidateOps()
		idx := slices.Index(ops, "stage new-aura")
		if idx < 0 || !slices.Contains(ops[idx+1:], "cleanup") {
			t.Fatalf("generic cleanup error prevented candidate_cleanup: ops=%v", ops)
		}
	})

	t.Run("side B non-bootloader cleanup failure does not inherit side A bootloader flag", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		l.sim.RebootDelay = 300 * time.Millisecond
		code, queued, body := l.compare(harnessToken, api.CompareRequest{Before: "new-aura", After: "7.3"})
		if code != 200 {
			t.Fatalf("compare: %d %s", code, body)
		}
		deadline := time.Now().Add(30 * time.Second)
		for {
			cur, _ := l.s.store.job(queued.ID)
			if strings.Contains(l.jobEvents(cur), "side B: staged as boot entry") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("side B never staged: %v", cur.Events)
			}
			time.Sleep(10 * time.Millisecond)
		}
		l.sim.SetCandidateCleanupErr(errors.New("btrfs snapshot busy"))
		l.cancelWhen(queued.ID, "side B: one-shot armed, rebooting into the candidate")
		j := l.wait(queued.ID, 60*time.Second)
		if !strings.Contains(j.Summary, "removing the candidate failed") || strings.Contains(j.Summary, "restoring the boot loader failed") {
			t.Fatalf("side B summary = %q, want removing-the-candidate error without bootloader wording", j.Summary)
		}
	})

	t.Run("staging refuses to dispatch when saving PendingCandidateJob fails", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		if code, _, body := l.set(harnessToken, api.SetRequest{
			Name:  "new-aura",
			Items: []api.SetItem{{Package: "aura", Source: api.SetRepo, Ref: "1.0.0b20-1"}, {Package: "linux-aurora", Source: api.SetRepo, Ref: candidateKernel}},
		}, "/api/sets"); code != 200 {
			t.Fatalf("set: %d %s", code, body)
		}
		if _, err := l.s.store.db.Exec(`CREATE TRIGGER block_pending_cand BEFORE UPDATE ON devices WHEN NEW.data LIKE '%pending_candidate_job%' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
			t.Fatal(err)
		}
		j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "new-aura"})
		l.expect(j, api.OutcomeInfra)
		if !strings.Contains(j.Summary, "disk full") {
			t.Fatalf("summary = %q, want persistence error", j.Summary)
		}
		if ops := l.sim.CandidateOps(); slices.Contains(ops, "stage new-aura") {
			t.Fatalf("candidate_stage dispatched despite failed owner write: ops=%v", ops)
		}
		v := l.s.dev(d.Name)
		v.mu.Lock()
		dirty, pending := v.dirty, v.d.PendingCandidateJob
		v.mu.Unlock()
		if dirty || pending != "" {
			t.Fatalf("dirty=%v pending=%q after failed owner save, want false and empty", dirty, pending)
		}
	})

	t.Run("tagged boot startup cleans pending candidate before generic cleanup", func(t *testing.T) {
		l, _ := compareLab(t, nil)
		d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
		// Stage and boot the simulated Mac onto a tagged entry, then mark a
		// prior candidate cleanup owner and inject a generic cleanup error.
		if _, err := l.sim.Stage(context.Background(), "stale-tag", api.StageArgs{}, nil); err != nil {
			t.Fatal(err)
		}
		if err := l.sim.BootOnce("maclab-stale-tag"); err != nil {
			t.Fatal(err)
		}
		l.sim.Reboot()
		l.waitDevice(func(d api.Device) bool { return d.Health.JobTag == "stale-tag" })
		v := l.s.dev(d.Name)
		v.mu.Lock()
		v.d.PendingCandidateJob = "prior-cand"
		v.dirty = true
		v.saveLocked()
		v.mu.Unlock()
		l.sim.SetCleanupErr(errors.New("mesa cleanup failed"))

		next := l.run(api.JobSpec{Kernel: l.artifact("krel=7.2-after behavior=ok")})
		l.expect(next, api.OutcomeInfra)
		if !strings.Contains(next.Summary, "mesa cleanup failed") {
			t.Fatalf("tagged startup generic cleanup error summary = %q, want mesa cleanup failed", next.Summary)
		}
		if next.Result.BootKernel == "7.2-after" {
			t.Fatalf("tagged startup executed incoming job 7.2-after despite generic cleanup failure")
		}
		if ops := l.sim.CandidateOps(); !slices.Contains(ops, "cleanup") {
			t.Fatalf("tagged boot startup skipped prior candidate_cleanup before generic cleanup: ops=%v, outcome=%s summary=%q", ops, next.Outcome, next.Summary)
		}
		v.mu.Lock()
		pending := v.d.PendingCandidateJob
		v.mu.Unlock()
		if pending != "" {
			t.Fatalf("pendingCandidateJob = %q after startup cleanup succeeded, want empty", pending)
		}
	})
}

func TestCompareSkipsCleanupOnConfirmedUnchangedStageRefusal(t *testing.T) {
	l, _ := compareLab(t, nil)
	d := l.waitDevice(func(d api.Device) bool { return len(d.Facts.Stack) > 0 })
	// Even when the device was already dirty before Compare started (and
	// startup cleanup fails so wasDirty stays true), a confirmed Unchanged
	// refusal must not send candidate_cleanup or job-specific CmdCleanup.
	v := l.s.dev(d.Name)
	v.mu.Lock()
	v.dirty = true
	v.mu.Unlock()
	l.sim.SetCleanupErr(errors.New("startup cleanup failed"))
	beforeCleanups := len(l.sim.CleanupCalls())
	l.sim.SetCandidateBehavior("7.3", "stage-refused")
	j := l.mustCompare(api.CompareRequest{Before: api.CompareCurrent, After: "7.3"})
	l.expect(j, api.OutcomeStageFailed)
	v.mu.Lock()
	stillDirty := v.dirty
	v.mu.Unlock()
	if !stillDirty {
		t.Fatal("v.dirty was cleared despite pre-existing dirt and failed startup cleanup")
	}
	ops := l.sim.CandidateOps()
	idx := slices.Index(ops, "stage 7.3")
	if idx < 0 {
		t.Fatalf("missing stage op: %v", ops)
	}
	if slices.Contains(ops[idx+1:], "cleanup") {
		t.Fatalf("Compare sent candidate_cleanup after confirmed unchanged stage refusal: %v", ops)
	}
	if calls := l.sim.CleanupCalls()[beforeCleanups:]; slices.Contains(calls, j.ID+":false") {
		t.Fatalf("Compare finalizer sent generic cleanup for %s after confirmed unchanged stage refusal: %v", j.ID, calls)
	}
	if !errors.Is(agentError{kind: api.CmdCandidateStage, msg: "refused", unchanged: true}, errStageUnchanged) {
		t.Fatal("agentError{unchanged: true} must match errStageUnchanged")
	}
	if errors.Is(agentError{kind: api.CmdCandidateStage, msg: "partial failure", unchanged: false}, errStageUnchanged) {
		t.Fatal("agentError{unchanged: false} must not match errStageUnchanged")
	}
}

// The runner of a Benchmark set writes metric ids and reason codes.
func TestCompareReadsABenchmarkSetsEntries(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bench.json")
	os.WriteFile(p, []byte(`[{"set":"`+testSet+`","metric":"7zip","category":"CPU","version":"26.06","value":50450,"unit":"MIPS","higher_is_better":true,"spread":null,"seconds":60,"cool_down":null,"api":null,"capacity":null,"reason":null},
{"set":"`+testSet+`","metric":"clpeak-fp32","category":"GPU","version":"3.0.5","value":null,"unit":"GFLOPS","higher_is_better":true,"spread":null,"seconds":2,"cool_down":{"seconds":0,"temp_c":41.0},"api":"Rusticl","capacity":null,"reason":"fell_back"}]`), 0o644)
	rs := readBench(p)
	if len(rs) != 2 || rs[0].Name != "7zip" || rs[0].Value == nil || *rs[0].Value != 50450 || rs[0].Note != "" {
		t.Fatalf("read %+v", rs)
	}
	if rs[1].Name != "clpeak-fp32" || rs[1].Value != nil || rs[1].Note != "fell_back" || rs[1].API != "Rusticl" {
		t.Errorf("read %+v", rs[1])
	}
}
