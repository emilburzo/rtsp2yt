// rtsp2yt relays an RTSP camera to YouTube Live, and keeps the broadcast up with the camera's last frame while the
// camera is down. One ffmpeg publishes at a time: the relay, or the slate. See README.md.
package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "health" {
		os.Exit(health(os.Getenv))
	}
	cfg, err := loadConfig(os.LookupEnv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s error: %v\n", stamp(time.Now()), err)
		os.Exit(2)
	}
	os.Exit(run(cfg))
}

// health is the liveness check: the main loop touches the heartbeat every second.
func health(getenv func(string) string) int {
	maxAge := 60 * time.Second
	if v := getenv("HEALTH_MAX_AGE"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			fmt.Fprintf(os.Stderr, "HEALTH_MAX_AGE must be a whole number of seconds, not %q\n", v)
			return 2
		}
		maxAge = time.Duration(n) * time.Second
	}
	fi, err := os.Stat(filepath.Join(orDefault(getenv("RUN_DIR"), defaultRunDir), "heartbeat"))
	if err != nil || time.Since(fi.ModTime()) >= maxAge {
		return 1
	}
	return 0
}

func run(cfg config) int {
	if err := os.MkdirAll(cfg.runDir, 0o755); err != nil {
		logf("error: can't create %s: %v", cfg.runDir, err)
		return 2
	}
	if err := os.MkdirAll(cfg.stateDir, 0o755); err != nil || syscall.Access(cfg.stateDir, 2) != nil {
		logf("warning: %s isn't writable, so a restart would lose the frame and the outage start", cfg.stateDir)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	fx := newFFmpeg(ctx, cfg)
	m := newMachine(cfg, fx)
	now := time.Now()
	if since, ok := loadOutage(cfg.stateDir); ok {
		m.restore(now, since)
	}
	if cfg.tlsVerify && strings.HasPrefix(cfg.youtubeURL, "rtmps://") &&
		(cfg.youtubeHost == "a.rtmp.youtube.com" || cfg.youtubeHost == "b.rtmp.youtube.com") {
		logf("warning: %s's certificate is for *.rtmps.youtube.com, so it fails verification: use %s.rtmps.youtube.com",
			cfg.youtubeHost, cfg.youtubeHost[:1])
	}
	logf("starting: %s, slate after %s down", ffmpegVersion(), dur(cfg.slateAfter))
	fx.status("idle")
	heartbeat(cfg.runDir)

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	m.tick(now)
	for {
		select {
		case <-ctx.Done():
			m.stop(time.Now())
			return 0
		case r := <-fx.probes:
			m.probed(time.Now(), r.ok, r.reason)
		case r := <-fx.builds:
			m.built(time.Now(), r.what, r.err)
		case e := <-fx.exits:
			m.exited(time.Now(), e.pub, e.code)
		case <-tick.C:
			heartbeat(cfg.runDir)
			m.tick(time.Now())
		}
	}
}

func ffmpegVersion() string {
	out, err := exec.Command("ffmpeg", "-hide_banner", "-version").Output()
	if err != nil {
		return "ffmpeg (unknown version)"
	}
	f := strings.Fields(strings.SplitN(string(out), "\n", 2)[0])
	if len(f) < 3 {
		return "ffmpeg (unknown version)"
	}
	return strings.Join(f[:3], " ")
}
