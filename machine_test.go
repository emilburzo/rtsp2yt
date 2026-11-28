package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type fakePub struct {
	kind     string
	distinct int64
	changed  time.Time
	whyMsg   string
}

func (p *fakePub) progress() (int64, time.Time) { return p.distinct, p.changed }
func (p *fakePub) why() string                  { return p.whyMsg }

// fakeFX records what the machine does, and fails the test if two publishers ever overlap.
type fakeFX struct {
	t           *testing.T
	logs        []string
	starts      []string
	live        *fakePub
	probes      int
	builds      int
	frameSaves  int
	outageSaves int
	clears      int
	savedSince  time.Time
	saveErr     error
	buildErr    error
}

func (f *fakeFX) startPublisher(kind string) (publisher, error) {
	if f.live != nil {
		f.t.Fatalf("starting a %s while a %s publishes", kind, f.live.kind)
	}
	f.live = &fakePub{kind: kind}
	f.starts = append(f.starts, kind)
	return f.live, nil
}

func (f *fakeFX) stopPublisher(p publisher) {
	if f.live == p.(*fakePub) {
		f.live = nil
	}
}

func (f *fakeFX) startProbe() { f.probes++ }
func (f *fakeFX) startBuild() { f.builds++ }

func (f *fakeFX) saveFrame() error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.frameSaves++
	return nil
}

func (f *fakeFX) saveOutage(since time.Time) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	f.outageSaves++
	f.savedSince = since
	return nil
}

func (f *fakeFX) clearOutage() error { f.clears++; return nil }
func (f *fakeFX) status(string)      {}
func (f *fakeFX) log(msg string)     { f.logs = append(f.logs, msg) }

func (f *fakeFX) count(substr string) int {
	n := 0
	for _, l := range f.logs {
		if strings.Contains(l, substr) {
			n++
		}
	}
	return n
}

// world plays the camera, YouTube and ffmpeg around the machine, one second per step: it answers probes and builds
// at once, and makes the live publisher progress, exit, or hang.
type world struct {
	t       *testing.T
	m       *machine
	fx      *fakeFX
	now     time.Time
	camera  func(time.Duration) bool // up, by time since the start
	youtube func(time.Duration) bool
	hang    func(time.Duration) bool // the publisher neither progresses nor exits
	t0      time.Time
}

func always(time.Duration) bool { return true }
func never(time.Duration) bool  { return false }

// between is true from a to b.
func between(a, b time.Duration) func(time.Duration) bool {
	return func(d time.Duration) bool { return d >= a && d < b }
}

func not(f func(time.Duration) bool) func(time.Duration) bool {
	return func(d time.Duration) bool { return !f(d) }
}

func testConfig() config {
	return config{
		slateAfter:   time.Hour,
		restartDelay: 15 * time.Second,
		stallTimeout: 30 * time.Second,
		rtspTimeout:  5 * time.Second,
		saveAfter:    time.Minute,
	}
}

func newWorld(t *testing.T) *world {
	fx := &fakeFX{t: t}
	t0 := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	w := &world{t: t, fx: fx, m: newMachine(testConfig(), fx), now: t0, t0: t0,
		camera: always, youtube: always, hang: never}
	return w
}

func (w *world) step() {
	w.now = w.now.Add(time.Second)
	d := w.now.Sub(w.t0)
	w.m.tick(w.now)
	for w.fx.probes > 0 {
		w.fx.probes--
		if w.camera(d) {
			w.m.probed(w.now, true, "")
		} else {
			w.m.probed(w.now, false, "[tcp] Connection to <url> failed: Connection refused")
		}
	}
	for w.fx.builds > 0 {
		w.fx.builds--
		if w.fx.buildErr != nil {
			w.m.built(w.now, "", w.fx.buildErr)
		} else {
			w.m.built(w.now, "the last frame", nil)
		}
	}
	p := w.fx.live
	switch {
	case p == nil || w.hang(d):
	case p.kind == "relay" && !w.camera(d):
		p.whyMsg = "[in#0/rtsp] Failed reading RTSP data: End of file"
		w.fx.live = nil
		w.m.exited(w.now, p, 0)
	case !w.youtube(d):
		p.whyMsg = "[tcp] Connection to <url> failed: Connection refused ... Error opening output files: Connection refused"
		w.fx.live = nil
		w.m.exited(w.now, p, 1)
	default:
		p.distinct++
		p.changed = w.now
	}
}

func (w *world) run(d time.Duration) {
	for end := w.now.Add(d); w.now.Before(end); {
		w.step()
	}
}

func (w *world) logged(substr string) bool { return w.fx.count(substr) > 0 }

func TestStreams(t *testing.T) {
	w := newWorld(t)
	w.run(10 * time.Second)
	if got := strings.Join(w.fx.starts, ","); got != "relay" {
		t.Fatalf("publishers %q, want relay", got)
	}
	if !w.logged("relay: streaming") || w.logged("camera: down") {
		t.Fatalf("log: %q", w.fx.logs)
	}
}

func TestSlateAfterAnHourAndBack(t *testing.T) {
	w := newWorld(t)
	w.camera = not(between(10*time.Second, 2*time.Hour))
	w.run(10*time.Second + time.Hour - time.Second)
	if w.logged("slate: starting") {
		t.Fatalf("the slate started before an hour: %q", w.fx.logs)
	}
	w.run(20 * time.Second)
	if !w.logged("slate: starting, with the last frame; the camera has been down for 1h00m") {
		t.Fatalf("no slate after an hour: %q", w.fx.logs)
	}
	w.run(time.Hour)
	if got := strings.Join(w.fx.starts, ","); got != "relay,slate,relay" {
		t.Fatalf("publishers %q, want relay,slate,relay", got)
	}
	for _, s := range []string{"camera: down (", "camera: answering again, stopping the slate", "camera: back after 2h00m"} {
		if !w.logged(s) {
			t.Errorf("no %q in %q", s, w.fx.logs)
		}
	}
	if w.fx.count("camera: down for ") != 11 { // every 10 minutes after the first
		t.Errorf("%d reminders that the camera is down, want 11", w.fx.count("camera: down for "))
	}
	if w.fx.frameSaves != 1 || w.fx.outageSaves != 1 || w.fx.clears != 1 {
		t.Errorf("frame saves %d, outage saves %d, clears %d: want 1 each", w.fx.frameSaves, w.fx.outageSaves, w.fx.clears)
	}
	if got := w.fx.savedSince.Sub(w.t0); got < 9*time.Second || got > 10*time.Second {
		t.Errorf("the outage was saved as starting at %s, want when the camera was last seen", got)
	}
}

func TestShortBlipWritesNothing(t *testing.T) {
	w := newWorld(t)
	w.camera = not(between(10*time.Second, 40*time.Second))
	w.run(2 * time.Minute)
	if w.fx.frameSaves+w.fx.outageSaves+w.fx.clears != 0 {
		t.Fatalf("a 30 s blip wrote to the state volume: %d frames, %d outages, %d clears",
			w.fx.frameSaves, w.fx.outageSaves, w.fx.clears)
	}
	if !w.logged("camera: back after") {
		t.Fatalf("log: %q", w.fx.logs)
	}
}

func TestYouTubeDownIsNoOutage(t *testing.T) {
	w := newWorld(t)
	w.youtube = not(between(10*time.Second, 2*time.Hour))
	w.run(2*time.Hour + time.Minute)
	if w.logged("slate:") || w.logged("camera: down") {
		t.Fatalf("a slate or an outage while the camera was up: %q", w.fx.starts)
	}
	failures := w.fx.count("relay: ffmpeg exited with 1")
	if failures < 11 || failures > 13 { // once per 10 minutes
		t.Errorf("the failure was logged %d times in 2 h, want about 12", failures)
	}
	if !w.logged("more times)") || !w.logged("relay: streaming") {
		t.Errorf("log: %q", w.fx.logs)
	}
}

func TestHangIsStopped(t *testing.T) {
	w := newWorld(t)
	w.hang = between(20*time.Second, 50*time.Second)
	w.run(30 * time.Second)
	if w.logged("no progress") {
		t.Fatalf("stopped too early: %q", w.fx.logs)
	}
	w.run(25 * time.Second)
	if !w.logged("relay: no progress for 30s, stopped ffmpeg") {
		t.Fatalf("not stopped after 30 s without progress: %q", w.fx.logs)
	}
	w.run(time.Minute)
	if w.fx.live == nil || w.fx.live.kind != "relay" || w.fx.count("relay: streaming") != 2 {
		t.Fatalf("not streaming again: %q", w.fx.logs)
	}
}

func TestRestartDuringOutage(t *testing.T) {
	w := newWorld(t)
	w.camera = never
	w.m.restore(w.now, w.now.Add(-2*time.Hour))
	w.run(5 * time.Second)
	if !w.logged("from before the restart") ||
		!w.logged("slate: starting, with the last frame; the camera has been down for 2h00m") {
		t.Fatalf("the slate didn't resume at once: %q", w.fx.logs)
	}
	if w.fx.outageSaves != 0 {
		t.Errorf("a restored outage was saved again")
	}
}

func TestSlateBuildFailureRetries(t *testing.T) {
	w := newWorld(t)
	w.camera = never
	w.fx.buildErr = errors.New("[libx264] broken")
	w.m.cfg.slateAfter = 0
	w.run(2 * time.Minute)
	if w.fx.count("slate: couldn't build it: [libx264] broken") != 1 {
		t.Fatalf("log: %q", w.fx.logs)
	}
	w.fx.buildErr = nil
	w.run(time.Minute)
	if w.fx.live == nil || w.fx.live.kind != "slate" {
		t.Fatalf("no slate once it builds: %q", w.fx.logs)
	}
}

func TestStaleExitIsIgnored(t *testing.T) {
	w := newWorld(t)
	w.camera = not(between(10*time.Second, 70*time.Second))
	w.m.cfg.slateAfter = 30 * time.Second
	w.run(60 * time.Second)
	slate := w.fx.live
	if slate == nil || slate.kind != "slate" {
		t.Fatalf("no slate: %q", w.fx.logs)
	}
	w.run(30 * time.Second)
	if w.fx.live == nil || w.fx.live.kind != "relay" {
		t.Fatalf("no relay after the slate: %q", w.fx.logs)
	}
	n := len(w.fx.logs)
	w.m.exited(w.now, slate, 255) // the stopped slate's exit, arriving late
	if len(w.fx.logs) != n || w.fx.live == nil {
		t.Fatalf("a stopped publisher's exit was acted on: %q", w.fx.logs[n:])
	}
}

func TestStop(t *testing.T) {
	w := newWorld(t)
	w.run(10 * time.Second)
	w.m.stop(w.now)
	if w.fx.frameSaves != 1 || w.fx.outageSaves != 0 || w.fx.live != nil {
		t.Fatalf("healthy stop: %d frame saves, %d outage saves, live %v", w.fx.frameSaves, w.fx.outageSaves, w.fx.live)
	}

	w = newWorld(t)
	w.camera = not(between(10*time.Second, time.Hour))
	w.run(30 * time.Second) // down for 20 s: not saved yet
	w.m.stop(w.now)
	if w.fx.frameSaves != 1 || w.fx.outageSaves != 1 {
		t.Fatalf("stop during an outage: %d frame saves, %d outage saves", w.fx.frameSaves, w.fx.outageSaves)
	}
}

func TestSaveFailureIsLoggedOnce(t *testing.T) {
	w := newWorld(t)
	w.camera = not(between(10*time.Second, time.Hour))
	w.fx.saveErr = errors.New("read-only file system")
	w.run(10 * time.Minute)
	if w.fx.count("can't save the outage") != 1 {
		t.Fatalf("log: %q", w.fx.logs)
	}
}
