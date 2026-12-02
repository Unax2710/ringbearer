//go:build !race

package main

import (
	"testing"
	"time"
)

// The Analysis tab opens fast on a full history, the Windows runner included: 45 days of 3000 calls.
// Without -race, which would measure the detector.
func TestAnalysisSpeed(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 6, 30, 23, 30, 0, 0, time.Local)
	write45Days(t, dir, now)
	c := &statsCache{}
	timed := func(what string, limit time.Duration) {
		t.Helper()
		start := time.Now()
		overviewOf(t, c, dir, now, "45d", "")
		if d := time.Since(start); d > limit {
			t.Errorf("%s: %s, want under %s", what, d, limit)
		}
	}
	timed("cold", 5*time.Second)
	timed("warm", time.Second)
}
