package main

import (
	"fmt"
	"time"
)

// The same failure every restartDelay (YouTube unreachable for hours, say) is logged once per reportQuiet, and so is
// a camera that stays down.
const reportQuiet = 10 * time.Minute

// effects is what the machine does to the world: ffmpeg runs, the state volume, the status, the log. Probes and
// slate builds run in the background, and come back as probed and built events.
type effects interface {
	startPublisher(kind string) (publisher, error) // kind: "relay" or "slate"
	stopPublisher(publisher)                       // returns once it's gone
	startProbe()
	startBuild()
	saveFrame() error
	saveOutage(since time.Time) error
	clearOutage() error
	status(state string)
	log(msg string)
}

// publisher is a running ffmpeg that publishes to YouTube.
type publisher interface {
	progress() (distinct int64, changed time.Time) // distinct output sizes seen so far, and when it last grew
	why() string                                   // why it stopped, from its messages
}

// machine decides what runs. All its methods run on one goroutine, so it needs no locks.
type machine struct {
	cfg config
	fx  effects

	pub       publisher // the one publishing ffmpeg, or nil
	mode      string    // what pub is: "relay" or "slate"
	started   time.Time // when pub started
	streaming bool      // pub's output has grown since it started
	probing   bool
	building  bool
	next      time.Time // when to try again, while nothing publishes
	nextProbe time.Time // when the slate next checks the camera

	outageSince time.Time // when YouTube last got the camera, while it's down
	outageSaved int       // whether the outage is on the state volume: 0 not yet, 1 yes, -1 it couldn't be
	lastSeen    time.Time // the relay's last progress
	nextReport  time.Time // when to log that the camera is still down

	lastMsg    string // the last failure logged, and how often it has repeated since
	repeats    int
	quietUntil time.Time
}

func newMachine(cfg config, fx effects) *machine { return &machine{cfg: cfg, fx: fx} }

// restore picks up an outage that was going on before a restart.
func (m *machine) restore(now, since time.Time) {
	m.outageSince = since
	m.outageSaved = 1
	m.nextReport = now.Add(reportQuiet)
	m.fx.log(fmt.Sprintf("camera: down since %s (%s ago), from before the restart", stamp(since), dur(now.Sub(since))))
}

func (m *machine) tick(now time.Time) {
	switch {
	case m.pub != nil:
		m.watch(now)
	case !m.probing && !m.building && !now.Before(m.next):
		m.probe()
	}
	if !m.outageSince.IsZero() && m.outageSaved == 0 && now.Sub(m.outageSince) >= m.cfg.saveAfter {
		m.save()
	}
}

func (m *machine) probe() {
	m.probing = true
	m.fx.startProbe()
}

func (m *machine) watch(now time.Time) {
	distinct, changed := m.pub.progress()
	if changed.Before(m.started) {
		changed = m.started
	}
	if distinct >= 2 && !m.streaming {
		m.streaming = true
		m.flushRepeats()
		m.lastMsg = ""
		m.fx.log(m.mode + ": streaming")
	}
	if m.mode == "relay" && m.streaming {
		m.cameraUp(now, changed)
	}
	if now.Sub(changed) >= m.cfg.stallTimeout {
		pub := m.pub
		m.fx.stopPublisher(pub)
		msg := fmt.Sprintf("%s: no progress for %s, stopped ffmpeg", m.mode, dur(m.cfg.stallTimeout))
		if w := pub.why(); w != "" {
			msg += ": " + w
		}
		m.report(now, msg)
		m.idle(now)
		return
	}
	if m.mode == "slate" && !m.probing && !now.Before(m.nextProbe) {
		m.probe()
	}
}

// probed takes a probe's result: whether the camera gave a video frame.
func (m *machine) probed(now time.Time, ok bool, reason string) {
	m.probing = false
	switch {
	case m.pub == nil:
		if ok {
			m.start(now, "relay")
			return
		}
		m.cameraDown(now, reason)
		if now.Sub(m.outageSince) >= m.cfg.slateAfter {
			m.building = true
			m.fx.startBuild()
			return
		}
		m.next = now.Add(m.cfg.restartDelay)
	case m.mode == "slate":
		if ok {
			// The outage only ends once the relay streams the camera again.
			m.fx.log("camera: answering again, stopping the slate")
			m.fx.stopPublisher(m.pub)
			m.pub = nil
			m.start(now, "relay")
			return
		}
		m.cameraDown(now, reason)
		m.nextProbe = now.Add(m.cfg.restartDelay)
	}
}

// built takes a slate build's result: what the slate shows, or why it couldn't be built.
func (m *machine) built(now time.Time, what string, err error) {
	m.building = false
	if m.pub != nil {
		return
	}
	if err != nil {
		m.report(now, "slate: couldn't build it: "+err.Error())
		m.next = now.Add(m.cfg.restartDelay)
		return
	}
	if m.start(now, "slate") {
		m.nextProbe = now.Add(m.cfg.restartDelay)
		m.fx.log(fmt.Sprintf("slate: starting, with %s; the camera has been down for %s", what, dur(now.Sub(m.outageSince))))
	}
}

// exited takes a publisher's exit. One that was stopped on purpose has been dealt with already.
func (m *machine) exited(now time.Time, p publisher, code int) {
	if p != m.pub {
		return
	}
	msg := fmt.Sprintf("%s: ffmpeg exited with %d", m.mode, code)
	if w := p.why(); w != "" {
		msg += ": " + w
	}
	m.report(now, msg)
	m.idle(now)
}

func (m *machine) start(now time.Time, kind string) bool {
	p, err := m.fx.startPublisher(kind)
	if err != nil {
		m.report(now, fmt.Sprintf("%s: can't start ffmpeg: %v", kind, err))
		m.idle(now)
		return false
	}
	m.pub, m.mode, m.started, m.streaming = p, kind, now, false
	m.fx.status(kind)
	return true
}

func (m *machine) idle(now time.Time) {
	m.pub, m.mode, m.streaming = nil, "", false
	m.fx.status("idle")
	m.next = now.Add(m.cfg.restartDelay)
}

func (m *machine) cameraDown(now time.Time, reason string) {
	if m.outageSince.IsZero() {
		m.outageSince = m.lastSeen
		if m.outageSince.IsZero() {
			m.outageSince = now
		}
		m.outageSaved = 0
		m.nextReport = now.Add(reportQuiet)
		m.fx.log("camera: down (" + reason + ")")
		return
	}
	if !now.Before(m.nextReport) {
		m.nextReport = now.Add(reportQuiet)
		m.fx.log(fmt.Sprintf("camera: down for %s (%s)", dur(now.Sub(m.outageSince)), reason))
	}
}

func (m *machine) cameraUp(now, seen time.Time) {
	m.lastSeen = seen
	if m.outageSince.IsZero() {
		return
	}
	m.fx.log("camera: back after " + dur(now.Sub(m.outageSince)))
	if m.outageSaved == 1 {
		if err := m.fx.clearOutage(); err != nil {
			m.fx.log("warning: can't clear the outage from the state volume: " + err.Error())
		}
	}
	m.outageSince, m.outageSaved = time.Time{}, 0
}

// save puts the frame and the outage's start on the state volume, once per outage.
func (m *machine) save() {
	err := m.fx.saveFrame()
	if err == nil {
		err = m.fx.saveOutage(m.outageSince)
	}
	if err != nil {
		m.fx.log("warning: can't save the outage, so a restart would lose the frame and the outage start: " + err.Error())
		m.outageSaved = -1
		return
	}
	m.outageSaved = 1
}

func (m *machine) report(now time.Time, msg string) {
	if msg == m.lastMsg && now.Before(m.quietUntil) {
		m.repeats++
		return
	}
	m.flushRepeats()
	m.fx.log(msg)
	m.lastMsg = msg
	m.quietUntil = now.Add(reportQuiet)
}

func (m *machine) flushRepeats() {
	if m.repeats > 0 {
		m.fx.log(fmt.Sprintf("(that repeated %d more times)", m.repeats))
	}
	m.repeats = 0
}

// stop is the shutdown: the state first, then the publisher.
func (m *machine) stop(now time.Time) {
	m.fx.log("stopping")
	if !m.outageSince.IsZero() {
		if m.outageSaved != 1 {
			m.save()
		}
	} else if err := m.fx.saveFrame(); err != nil { // for a camera that drops while this restarts
		m.fx.log("warning: can't save the frame: " + err.Error())
	}
	if m.pub != nil {
		m.fx.stopPublisher(m.pub)
		m.pub = nil
	}
}
