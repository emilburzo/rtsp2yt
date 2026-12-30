package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// ffmpeg is the machine's effects for real: ffmpeg runs, and files in the state and run directories.
type ffmpeg struct {
	ctx    context.Context // done at shutdown: kills probes and builds
	cfg    config
	bin    string // ffmpeg; tests put a stand-in there
	red    redactor
	probes chan probeResult
	builds chan buildResult
	exits  chan exitResult

	slateID   string // what the slate in runDir was built from; only the build goroutine uses these
	slateWhat string
}

type probeResult struct {
	ok     bool
	reason string
}

type buildResult struct {
	what string
	err  error
}

type exitResult struct {
	pub  publisher
	code int
}

func newFFmpeg(ctx context.Context, cfg config) *ffmpeg {
	return &ffmpeg{
		ctx:    ctx,
		cfg:    cfg,
		bin:    "ffmpeg",
		red:    newRedactor(cfg.rtspURL, cfg.youtubeURL),
		probes: make(chan probeResult, 1),
		builds: make(chan buildResult, 1),
		exits:  make(chan exitResult, 4),
	}
}

func (f *ffmpeg) path(name string) string      { return filepath.Join(f.cfg.runDir, name) }
func (f *ffmpeg) statePath(name string) string { return filepath.Join(f.cfg.stateDir, name) }

func (f *ffmpeg) log(msg string)      { logf("%s", msg) }
func (f *ffmpeg) status(state string) { writeStatus(f.cfg.runDir, state) }

func (f *ffmpeg) rtspTimeoutUs() string {
	return strconv.FormatInt(f.cfg.rtspTimeout.Microseconds(), 10)
}

// The YouTube output: certificate and hostname checks (whether ffmpeg makes them by default depends on its version),
// and a timeout on the connection's reads and writes.
func (f *ffmpeg) youtubeArgs() []string {
	var a []string
	if strings.HasPrefix(f.cfg.youtubeURL, "rtmps://") {
		if f.cfg.tlsVerify {
			a = append(a, "-tls_verify", "1", "-ca_file", f.cfg.caFile, "-verifyhost", f.cfg.youtubeHost)
		} else {
			a = append(a, "-tls_verify", "0")
		}
	}
	return append(a, "-rw_timeout", "20000000", "-f", "flv", "-flvflags", "no_duration_filesize", f.cfg.youtubeURL)
}

func (f *ffmpeg) publisherArgs(kind string) []string {
	a := []string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "warning", "-y", "-progress", "pipe:3",
		"-stats_period", "1"}
	if kind == "slate" {
		a = append(a,
			"-re", "-stream_loop", "-1", "-i", f.path("slate.mp4"),
			"-re", "-stream_loop", "-1", "-i", f.path("silence.m4a"),
			"-map", "0:v:0", "-map", "1:a:0", "-c", "copy")
		return append(a, f.youtubeArgs()...)
	}
	a = append(a, "-err_detect", "ignore_err",
		"-rtsp_transport", "tcp", "-timeout", f.rtspTimeoutUs(), "-fflags", "+genpts",
		"-probesize", "5000000", "-analyzeduration", "5000000", "-i", f.cfg.rtspURL,
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
		"-map", "0:v:0", "-map", "1:a:0", "-c:v", "copy", "-c:a", "aac", "-b:a", "64k", "-shortest")
	a = append(a, f.youtubeArgs()...)
	// The second output keeps the latest keyframe, as received (no decoding), in memory.
	return append(a, "-map", "0:v:0", "-c:v", "copy", "-bsf:v", "dump_extra=freq=keyframe,noise=drop=not(key)",
		"-f", "image2", "-update", "1", "-atomic_writing", "1", f.path("keyframe.h264"))
}

// proc is a publishing ffmpeg. Its progress comes through a pipe (-progress pipe:3), its messages through another.
type proc struct {
	cmd      *exec.Cmd
	red      redactor
	done     chan struct{} // closed once it has exited and both pipes are drained
	distinct atomic.Int64
	changed  atomic.Int64 // UnixNano
	mu       sync.Mutex
	lines    []string // its last messages
}

const keepLines = 200

func (p *proc) progress() (int64, time.Time) {
	return p.distinct.Load(), time.Unix(0, p.changed.Load())
}

func (p *proc) why() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return why(p.lines, p.red)
}

// readProgress counts the distinct total_size values in ffmpeg's progress reports: its output growing.
func (p *proc) readProgress(r io.Reader) {
	var last int64 = -1
	s := bufio.NewScanner(r)
	for s.Scan() {
		v, ok := strings.CutPrefix(s.Text(), "total_size=")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n == last {
			continue
		}
		last = n
		p.distinct.Add(1)
		p.changed.Store(time.Now().UnixNano())
	}
}

func (p *proc) readMessages(r io.Reader) {
	s := bufio.NewScanner(r)
	s.Buffer(make([]byte, 64*1024), 1024*1024)
	for s.Scan() {
		p.mu.Lock()
		p.lines = append(p.lines, s.Text())
		if len(p.lines) > 2*keepLines {
			p.lines = append([]string(nil), p.lines[len(p.lines)-keepLines:]...)
		}
		p.mu.Unlock()
	}
}

// writeLog leaves its last messages, redacted, in runDir/ffmpeg.log.
func (p *proc) writeLog(path string) {
	p.mu.Lock()
	lines := p.lines
	if len(lines) > keepLines {
		lines = lines[len(lines)-keepLines:]
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(p.red.line(l))
		b.WriteByte('\n')
	}
	p.mu.Unlock()
	_ = os.WriteFile(path, []byte(b.String()), 0o644)
}

func (f *ffmpeg) startPublisher(kind string) (publisher, error) {
	progressR, progressW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	messagesR, messagesW, err := os.Pipe()
	if err != nil {
		progressR.Close()
		progressW.Close()
		return nil, err
	}
	cmd := exec.Command(f.bin, f.publisherArgs(kind)...)
	cmd.Stderr = messagesW
	cmd.ExtraFiles = []*os.File{progressW} // fd 3
	err = cmd.Start()
	// ffmpeg holds the write ends now: the pipes reach EOF when it exits.
	progressW.Close()
	messagesW.Close()
	if err != nil {
		progressR.Close()
		messagesR.Close()
		return nil, err
	}
	p := &proc{cmd: cmd, red: f.red, done: make(chan struct{})}
	p.changed.Store(time.Now().UnixNano())
	var drained sync.WaitGroup
	drained.Add(2)
	go func() { defer drained.Done(); p.readProgress(progressR) }()
	go func() { defer drained.Done(); p.readMessages(messagesR) }()
	go func() {
		err := cmd.Wait()
		// ffmpeg is gone, so the pipes are at EOF, unless something it started holds them: don't wait forever.
		finished := make(chan struct{})
		go func() { drained.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
		}
		progressR.Close() // also ends a read that's still waiting
		messagesR.Close()
		<-finished
		p.writeLog(f.path("ffmpeg.log"))
		close(p.done)
		f.exits <- exitResult{p, exitCode(err)}
	}()
	return p, nil
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		if err != nil {
			return -1
		}
		return 0
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

// stopPublisher asks ffmpeg to stop, then kills it after 5 s: closing the output can hang on a dead connection.
func (f *ffmpeg) stopPublisher(pub publisher) {
	p := pub.(*proc)
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		return
	case <-time.After(5 * time.Second):
	}
	_ = p.cmd.Process.Kill()
	<-p.done
}

// runFFmpeg runs a short ffmpeg, killed at shutdown or after timeout. Its error says why, from its messages.
func (f *ffmpeg) runFFmpeg(timeout time.Duration, args ...string) error {
	ctx, cancel := context.WithTimeout(f.ctx, timeout)
	defer cancel()
	var messages bytes.Buffer
	cmd := exec.CommandContext(ctx, f.bin, append([]string{"-hide_banner", "-nostdin", "-nostats", "-loglevel", "error"}, args...)...)
	cmd.Stderr = &messages
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return fmt.Errorf("no result within %s", dur(timeout))
	}
	if w := why(splitLines(messages.String()), f.red); w != "" {
		return errors.New(w)
	}
	return err
}

// startProbe checks the camera without publishing anything: up if it gives a video frame.
func (f *ffmpeg) startProbe() {
	go func() {
		err := f.runFFmpeg(2*f.cfg.rtspTimeout+10*time.Second,
			"-rtsp_transport", "tcp", "-timeout", f.rtspTimeoutUs(), "-i", f.cfg.rtspURL,
			"-map", "0:v:0", "-c", "copy", "-frames:v", "1", "-f", "null", "-")
		r := probeResult{ok: err == nil}
		if err != nil {
			r.reason = err.Error()
		}
		select {
		case f.probes <- r:
		case <-f.ctx.Done():
		}
	}()
}

func (f *ffmpeg) startBuild() {
	go func() {
		what, err := f.buildSlate()
		select {
		case f.builds <- buildResult{what, err}:
		case <-f.ctx.Done():
		}
	}()
}

// buildSlate makes a 10.24 s clip of the newest frame, with the text on it: 256 video frames at 25 fps, and 10.24 s of
// AAC silence looped beside it, each on its own so neither drifts. MP4, since -stream_loop needs to seek. Copy-looping
// them costs next to no CPU. It's built once per frame.
func (f *ffmpeg) buildSlate() (string, error) {
	src := newestFrame(f.path("keyframe.h264"), f.statePath("frame.h264"))
	id := "black"
	if src != "" {
		if b, err := os.ReadFile(src); err == nil {
			id = fmt.Sprintf("%x", sha256.Sum256(b))
		}
	}
	if id == f.slateID && fileSize(f.path("slate.mp4")) > 0 && fileSize(f.path("silence.m4a")) > 0 {
		return f.slateWhat, nil
	}
	f.slateID = ""
	const timeout = 2 * time.Minute
	input := []string{"-f", "lavfi", "-i", "color=c=black:s=1280x720:r=25"}
	what := "a black frame"
	w, h := 1280, 720
	if id != "black" {
		if err := f.runFFmpeg(timeout, "-y", "-i", src, "-frames:v", "1", "-update", "1", f.path("frame.png")); err != nil {
			f.log("slate: can't decode the saved frame, using black: " + err.Error())
			id = "black"
		} else {
			input = []string{"-loop", "1", "-framerate", "25", "-i", f.path("frame.png")}
			what = "the last frame"
			if pw, ph, err := pngSize(f.path("frame.png")); err == nil {
				w, h = pw, ph
			}
		}
	}
	defer os.Remove(f.path("frame.png"))
	// The text never costs the slate.
	text, err := f.textFilter(w, h)
	if err != nil {
		f.log("slate: can't draw the text, so it goes without: " + err.Error())
	}
	err = f.encodeSlate(timeout, input, text)
	if err != nil && text != "" && f.ctx.Err() == nil {
		f.log("slate: can't draw the text, so it goes without: " + err.Error())
		err = f.encodeSlate(timeout, input, "")
	}
	if err != nil {
		return "", err
	}
	if fileSize(f.path("silence.m4a")) == 0 {
		if err := f.runFFmpeg(timeout, "-y", "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "10.24",
			"-c:a", "aac", "-b:a", "64k", "-f", "mp4", f.path("silence.m4a")); err != nil {
			return "", err
		}
	}
	f.slateID, f.slateWhat = id, what
	return what, nil
}

// encodeSlate encodes the slate's video, through filter if there's one. Constant QP and no B-frames: every keyframe in
// the loop decodes to the same picture.
func (f *ffmpeg) encodeSlate(timeout time.Duration, input []string, filter string) error {
	vf := "format=yuv420p"
	if filter != "" {
		vf = filter + "," + vf
	}
	args := append([]string{"-y"}, input...)
	args = append(args, "-frames:v", "256", "-vf", vf,
		"-c:v", "libx264", "-preset", "veryfast", "-tune", "stillimage", "-profile:v", "main", "-qp", "20", "-bf", "0",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0", "-f", "mp4", f.path("slate.mp4"))
	return f.runFFmpeg(timeout, args...)
}

// slateFont is the image's. Without it, ffmpeg asks fontconfig for a sans font.
const slateFont = "/usr/share/fonts/opensans/OpenSans-Bold.ttf"

// textFilter draws the slate's text in the middle of a w×h picture, white in a translucent black box, sized to the
// picture: a tenth of its height, smaller if the longest line wouldn't fit. The text goes through a file, so it needs
// no escaping, and expansion=none draws it as it is.
func (f *ffmpeg) textFilter(w, h int) (string, error) {
	if f.cfg.slateText == "" {
		return "", nil
	}
	if err := os.WriteFile(f.path("slate.txt"), []byte(f.cfg.slateText), 0o644); err != nil {
		return "", err
	}
	longest := 1
	for _, line := range strings.Split(f.cfg.slateText, "\n") {
		longest = max(longest, utf8.RuneCountInString(line))
	}
	// Characters average ~0.6 of the size in width, so the longest line takes up to ~80% of the width.
	size := max(1, min(h/10, w*8/(6*longest)))
	opts := []string{}
	if fileSize(slateFont) > 0 {
		opts = append(opts, "fontfile="+filterValue(slateFont))
	}
	opts = append(opts, "textfile="+filterValue(f.path("slate.txt")), "expansion=none", "text_align=C",
		"fontsize="+strconv.Itoa(size), "fontcolor=white", "box=1", "boxcolor=black@0.6",
		fmt.Sprintf("boxborderw=%d|%d", h/24, h/14), "x=(w-text_w)/2", "y=(h-text_h)/2")
	return "drawtext=" + strings.Join(opts, ":"), nil
}

// filterValue escapes an option value for a filtergraph: for the option (\ ' :), then for the graph (\ ' [ ] , ;).
func filterValue(s string) string {
	return escape(escape(s, `\':`), `\'[],;`)
}

func escape(s, special string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(special, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func pngSize(path string) (int, int, error) {
	fh, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer fh.Close()
	c, err := png.DecodeConfig(fh)
	return c.Width, c.Height, err
}

func (f *ffmpeg) saveFrame() error {
	b, err := os.ReadFile(f.path("keyframe.h264"))
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(b) == 0) {
		return nil // the relay hasn't kept one yet
	}
	if err != nil {
		return err
	}
	return writeAtomic(f.statePath("frame.h264"), b)
}

func (f *ffmpeg) saveOutage(since time.Time) error {
	return writeAtomic(f.statePath("outage"), []byte(strconv.FormatInt(since.Unix(), 10)+"\n"))
}

func (f *ffmpeg) clearOutage() error {
	err := os.Remove(f.statePath("outage"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
