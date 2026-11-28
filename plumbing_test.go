package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testRTSP    = "rtsp://admin:camera-pass@192.0.2.8:554/Streaming/Channels/101"
	testYouTube = "rtmps://a.rtmps.youtube.com/live2/abcd-efgh-ijkl-mnop-qrst"
)

func TestRedact(t *testing.T) {
	r := newRedactor(testRTSP, testYouTube)
	for in, want := range map[string]string{
		"Error opening input file " + testRTSP + ".":                        "Error opening input file ***.",
		"[out#0/flv @ 0x7f38b0bcf340] Error opening output " + testYouTube:  "[out#0/flv] Error opening output ***",
		"publishing abcd-efgh-ijkl-mnop-qrst failed":                        "publishing *** failed",
		"auth admin:camera-pass rejected":                                   "auth *** rejected",
		"[tcp @ 0x55d1] Connection to tcp://192.0.2.8:554?timeout=5 failed": "[tcp] Connection to <url> failed",
	} {
		if got := r.line(in); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWhy(t *testing.T) {
	r := newRedactor(testRTSP, testYouTube)
	lines := []string{
		"[rtmps @ 0x1] Handshaking...",
		"[tls @ 0x2] error:0A000086:SSL routines::certificate verify failed",
		"    Last message repeated 1 times",
		"[out#0/flv @ 0x3] Error opening output " + testYouTube + ": I/O error",
		"",
	}
	want := "[tls] error:0A000086:SSL routines::certificate verify failed ... [out#0/flv] Error opening output ***: I/O error"
	if got := why(lines, r); got != want {
		t.Errorf("why = %q, want %q", got, want)
	}
	if got := why([]string{"just this"}, r); got != "just this" {
		t.Errorf("why = %q", got)
	}
	if got := why(nil, r); got != "" {
		t.Errorf("why(nil) = %q", got)
	}
}

func TestDur(t *testing.T) {
	for d, want := range map[time.Duration]string{
		5 * time.Second: "5s", 65 * time.Second: "1m05s", time.Hour: "1h00m", 2*time.Hour + 5*time.Minute: "2h05m",
	} {
		if got := dur(d); got != want {
			t.Errorf("dur(%s) = %q, want %q", d, got, want)
		}
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestConfig(t *testing.T) {
	c, err := loadConfig(env(map[string]string{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube}))
	if err != nil {
		t.Fatal(err)
	}
	if c.slateAfter != time.Hour || c.restartDelay != 15*time.Second || c.stallTimeout != 30*time.Second ||
		c.rtspTimeout != 5*time.Second || c.saveAfter != time.Minute || !c.tlsVerify ||
		c.youtubeHost != "a.rtmps.youtube.com" || c.stateDir != "/state" || c.runDir != defaultRunDir {
		t.Errorf("defaults: %+v", c)
	}
	for _, bad := range []map[string]string{
		{"YOUTUBE_URL": testYouTube},
		{"RTSP_URL": testRTSP},
		{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube, "SLATE_AFTER": "1h"},
		{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube, "RESTART_DELAY": "0"},
		{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube, "TLS_VERIFY": "maybe"},
	} {
		if _, err := loadConfig(env(bad)); err == nil {
			t.Errorf("no error for %v", bad)
		}
	}
	c, _ = loadConfig(env(map[string]string{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube, "TLS_VERIFY": "0", "SLATE_AFTER": "0"}))
	if c.tlsVerify || c.slateAfter != 0 {
		t.Errorf("TLS_VERIFY=0 SLATE_AFTER=0: %+v", c)
	}
}

func TestArgs(t *testing.T) {
	c, _ := loadConfig(env(map[string]string{"RTSP_URL": testRTSP, "YOUTUBE_URL": testYouTube}))
	f := newFFmpeg(context.Background(), c)
	relay := strings.Join(f.publisherArgs("relay"), " ")
	for _, s := range []string{"-timeout 5000000", "-tls_verify 1 -ca_file /etc/ssl/certs/ca-certificates.crt -verifyhost a.rtmps.youtube.com",
		"-f flv -flvflags no_duration_filesize " + testYouTube, "noise=drop=not(key)", "-progress pipe:3"} {
		if !strings.Contains(relay, s) {
			t.Errorf("relay args lack %q: %s", s, relay)
		}
	}
	if slate := strings.Join(f.publisherArgs("slate"), " "); !strings.Contains(slate, "-stream_loop -1") ||
		strings.Contains(slate, testRTSP) {
		t.Errorf("slate args: %s", slate)
	}
	c.youtubeURL = "rtmp://example.net/live2/key"
	if strings.Contains(strings.Join(newFFmpeg(context.Background(), c).publisherArgs("relay"), " "), "tls_verify") {
		t.Error("TLS options for rtmp://")
	}
}

func TestHealth(t *testing.T) {
	dir := t.TempDir()
	e := env(map[string]string{"RUN_DIR": dir})
	if health(e) == 0 {
		t.Error("healthy without a heartbeat")
	}
	heartbeat(dir)
	if health(e) != 0 {
		t.Error("unhealthy with a fresh heartbeat")
	}
	old := time.Now().Add(-2 * time.Minute)
	_ = os.Chtimes(filepath.Join(dir, "heartbeat"), old, old)
	if health(e) == 0 {
		t.Error("healthy with a 2 min old heartbeat")
	}
}

func TestStateFiles(t *testing.T) {
	dir := t.TempDir()
	if _, ok := loadOutage(dir); ok {
		t.Fatal("an outage in an empty directory")
	}
	c := config{stateDir: dir, runDir: t.TempDir()}
	f := newFFmpeg(context.Background(), c)
	since := time.Unix(1795870000, 0)
	if err := f.saveOutage(since); err != nil {
		t.Fatal(err)
	}
	if got, ok := loadOutage(dir); !ok || !got.Equal(since) {
		t.Fatalf("loadOutage = %v %v", got, ok)
	}
	if err := f.saveFrame(); err != nil || fileSize(filepath.Join(dir, "frame.h264")) != 0 {
		t.Fatalf("saveFrame without a keyframe: %v", err)
	}
	_ = os.WriteFile(filepath.Join(c.runDir, "keyframe.h264"), []byte("frame"), 0o644)
	if err := f.saveFrame(); err != nil || fileSize(filepath.Join(dir, "frame.h264")) != 5 {
		t.Fatalf("saveFrame: %v", err)
	}
	if err := f.clearOutage(); err != nil {
		t.Fatal(err)
	}
	if err := f.clearOutage(); err != nil {
		t.Fatalf("clearing twice: %v", err)
	}
}

// fakeFFmpeg is a stand-in for ffmpeg: a shell script.
func fakeFFmpeg(t *testing.T, script string) *ffmpeg {
	bin := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	c := config{rtspURL: testRTSP, youtubeURL: testYouTube, runDir: t.TempDir(), stateDir: t.TempDir(),
		rtspTimeout: time.Second}
	f := newFFmpeg(context.Background(), c)
	f.bin = bin
	return f
}

func TestPublisherPlumbing(t *testing.T) {
	f := fakeFFmpeg(t, `
echo total_size=100 >&3
echo total_size=100 >&3
echo total_size=250 >&3
echo "[tls @ 0x55d1] error:0A000086:SSL routines::certificate verify failed" >&2
echo "[out#0/flv @ 0x55d2] Error opening output `+testYouTube+`: I/O error" >&2
exit 1
`)
	pub, err := f.startPublisher("relay")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-f.exits:
		if e.pub != pub || e.code != 1 {
			t.Fatalf("exit %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no exit event")
	}
	if distinct, _ := pub.progress(); distinct != 2 {
		t.Errorf("%d distinct sizes, want 2", distinct)
	}
	if w := pub.why(); !strings.Contains(w, "certificate verify failed") || strings.Contains(w, "abcd-efgh") {
		t.Errorf("why = %q", w)
	}
	b, _ := os.ReadFile(f.path("ffmpeg.log"))
	if !strings.Contains(string(b), "certificate verify failed") || strings.Contains(string(b), "abcd-efgh") {
		t.Errorf("ffmpeg.log: %q", b)
	}
}

func TestStopPublisherKillsAStubbornOne(t *testing.T) {
	f := fakeFFmpeg(t, `trap '' TERM
while :; do sleep 1; done
`)
	pub, err := f.startPublisher("slate")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // let the shell set its trap
	start := time.Now()
	f.stopPublisher(pub)
	if d := time.Since(start); d < 5*time.Second || d > 8*time.Second {
		t.Errorf("stopped after %s, want SIGTERM ignored, then a kill after 5 s", d)
	}
	if e := <-f.exits; e.code != 137 {
		t.Errorf("exit code %d, want 137 (killed)", e.code)
	}
}

func TestProbe(t *testing.T) {
	f := fakeFFmpeg(t, `echo "[in#0 @ 0x1] Error opening input: Server returned 404 Not Found" >&2; exit 1`)
	f.startProbe()
	if r := <-f.probes; r.ok || r.reason != "[in#0] Error opening input: Server returned 404 Not Found" {
		t.Errorf("probe = %+v", r)
	}
	f = fakeFFmpeg(t, `exit 0`)
	f.startProbe()
	if r := <-f.probes; !r.ok {
		t.Errorf("probe = %+v", r)
	}
	f = fakeFFmpeg(t, `sleep 60`)
	f.cfg.rtspTimeout = 0 // the probe's limit becomes 10 s
	start := time.Now()
	f.startProbe()
	if r := <-f.probes; r.ok || !strings.Contains(r.reason, "no result within 10s") || time.Since(start) > 20*time.Second {
		t.Errorf("hung probe = %+v after %s", r, time.Since(start))
	}
}
