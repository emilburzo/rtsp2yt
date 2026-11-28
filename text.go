package main

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var logMu sync.Mutex

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05") }

// logf writes one line to stdout. Safe from any goroutine.
func logf(format string, a ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	fmt.Fprintf(os.Stdout, "%s %s\n", stamp(time.Now()), fmt.Sprintf(format, a...))
}

func dur(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	case s >= 60:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// redactor takes the secrets out of ffmpeg's messages: both URLs, the stream key, the camera's user:password, and any
// other URL. It also shortens ffmpeg's "[component @ 0xaddress]" prefixes to "[component]".
type redactor struct{ secrets []string }

var (
	urlRE  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`)
	addrRE = regexp.MustCompile(`^\[([^\] ]+) @ 0x[0-9a-f]+\] `)
	errRE  = regexp.MustCompile(`(?i)error|fail|refused|timed out|not found|denied|unreachable|reset|broken|end of file|invalid`)
)

func newRedactor(rtspURL, youtubeURL string) redactor {
	s := []string{rtspURL, youtubeURL}
	if i := strings.LastIndex(youtubeURL, "/"); i >= 0 && len(youtubeURL)-i-1 >= 4 {
		s = append(s, youtubeURL[i+1:])
	}
	if i := strings.Index(rtspURL, "://"); i >= 0 {
		if j := strings.Index(rtspURL[i+3:], "@"); j > 0 {
			s = append(s, rtspURL[i+3:i+3+j])
		}
	}
	var r redactor
	for _, x := range s {
		if x != "" {
			r.secrets = append(r.secrets, x)
		}
	}
	// Longest first, so that a URL goes before the parts of it.
	sort.Slice(r.secrets, func(a, b int) bool { return len(r.secrets[a]) > len(r.secrets[b]) })
	return r
}

func (r redactor) line(s string) string {
	for _, x := range r.secrets {
		s = strings.ReplaceAll(s, x, "***")
	}
	s = urlRE.ReplaceAllString(s, "<url>")
	return addrRE.ReplaceAllString(s, "[$1] ")
}

func splitLines(s string) []string {
	return strings.FieldsFunc(s, func(c rune) bool { return c == '\n' || c == '\r' })
}

// why says why an ffmpeg run failed: the first error in its messages, and its last message.
func why(lines []string, r redactor) string {
	var kept []string
	for _, l := range lines {
		if strings.TrimSpace(l) == "" || strings.Contains(l, "Last message repeated") {
			continue
		}
		kept = append(kept, r.line(l))
	}
	if len(kept) == 0 {
		return ""
	}
	last := kept[len(kept)-1]
	for _, l := range kept {
		if errRE.MatchString(l) {
			if l != last {
				return l + " ... " + last
			}
			break
		}
	}
	return last
}
