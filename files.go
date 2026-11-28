package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// writeAtomic replaces a file in one step: a restart never finds half of one.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadOutage(stateDir string) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(stateDir, "outage"))
	if err != nil {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

func heartbeat(runDir string) {
	path := filepath.Join(runDir, "heartbeat")
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		_ = os.WriteFile(path, nil, 0o644)
	}
}

func writeStatus(runDir, state string) {
	_ = os.WriteFile(filepath.Join(runDir, "status"), []byte(state+" "+time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// newestFrame is the newer of the frame in memory and the one on the state volume, or "" if there's neither.
func newestFrame(inMemory, saved string) string {
	a, errA := os.Stat(inMemory)
	b, errB := os.Stat(saved)
	okA := errA == nil && a.Size() > 0
	okB := errB == nil && b.Size() > 0
	switch {
	case okA && (!okB || a.ModTime().After(b.ModTime())):
		return inMemory
	case okB:
		return saved
	}
	return ""
}
