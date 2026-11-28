package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRunDir    = "/dev/shm/rtsp2yt"
	defaultSlateText = "Camera offline"
)

// lookup reads the environment: os.LookupEnv, or a test's map.
type lookup func(string) (string, bool)

func (l lookup) get(name string) string {
	v, _ := l(name)
	return v
}

type config struct {
	rtspURL      string
	youtubeURL   string
	youtubeHost  string
	slateAfter   time.Duration // without the camera, before the slate starts
	restartDelay time.Duration // between attempts
	stallTimeout time.Duration // without progress, before ffmpeg is killed
	rtspTimeout  time.Duration // without data from the camera, before ffmpeg gives up
	saveAfter    time.Duration // into an outage, before it's written to the state volume
	stateDir     string        // persistent: the last frame and the outage's start
	runDir       string        // in memory: the latest keyframe, the slate, the status and the heartbeat
	tlsVerify    bool
	caFile       string
	slateText    string // drawn on the slate; "" for none
}

func loadConfig(env lookup) (config, error) {
	getenv := env.get
	c := config{
		rtspURL:    getenv("RTSP_URL"),
		youtubeURL: getenv("YOUTUBE_URL"),
		stateDir:   orDefault(getenv("STATE_DIR"), "/state"),
		runDir:     orDefault(getenv("RUN_DIR"), defaultRunDir),
		caFile:     orDefault(getenv("CA_FILE"), "/etc/ssl/certs/ca-certificates.crt"),
		slateText:  defaultSlateText,
	}
	if v, ok := env("SLATE_TEXT"); ok { // set but empty: no text
		c.slateText = strings.TrimSpace(v)
	}
	if c.rtspURL == "" {
		return c, errors.New("RTSP_URL is not set")
	}
	if c.youtubeURL == "" {
		return c, errors.New("YOUTUBE_URL is not set")
	}
	u, err := url.Parse(c.youtubeURL)
	if err != nil || u.Hostname() == "" {
		return c, errors.New("YOUTUBE_URL isn't a URL with a host")
	}
	c.youtubeHost = u.Hostname()
	for _, s := range []struct {
		name string
		def  int
		min  int
		dst  *time.Duration
	}{
		{"SLATE_AFTER", 3600, 0, &c.slateAfter},
		{"RESTART_DELAY", 15, 1, &c.restartDelay},
		{"STALL_TIMEOUT", 30, 1, &c.stallTimeout},
		{"RTSP_TIMEOUT", 5, 1, &c.rtspTimeout},
		{"SAVE_AFTER", 60, 0, &c.saveAfter},
	} {
		n := s.def
		if v := getenv(s.name); v != "" {
			if n, err = strconv.Atoi(v); err != nil || n < s.min {
				return c, fmt.Errorf("%s must be a whole number of seconds, at least %d, not %q", s.name, s.min, v)
			}
		}
		*s.dst = time.Duration(n) * time.Second
	}
	switch v := strings.ToLower(getenv("TLS_VERIFY")); v {
	case "", "1", "true", "yes", "on":
		c.tlsVerify = true
	case "0", "false", "no", "off":
	default:
		return c, fmt.Errorf("TLS_VERIFY must be 1 or 0, not %q", v)
	}
	return c, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
