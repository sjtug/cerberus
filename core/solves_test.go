package core

import (
	"testing"
	"time"
)

func TestEscalationBits(t *testing.T) {
	for _, tt := range []struct {
		solves float64
		after  int
		want   int
	}{
		{0, 100, 0},
		{99.9, 100, 0},
		{100, 100, 1},
		{199.9, 100, 1},
		{200, 100, 2},
		{400, 100, 3},
		{1e6, -1, 0},
		{1e6, 0, 0},
	} {
		if got := escalationBits(tt.solves, tt.after); got != tt.want {
			t.Errorf("escalationBits(%v, %d) = %d, want %d", tt.solves, tt.after, got, tt.want)
		}
	}
}

func TestSolveCounterHalves(t *testing.T) {
	now := time.Now()
	c := solveCounter{last: now}
	c.add(8, now)
	if got := c.add(0, now.Add(-time.Minute)); got != 8 {
		t.Errorf("count after the clock went backwards = %v, want 8", got)
	}
	if got := c.add(0, now.Add(SolveHalfLife)); got != 4 {
		t.Errorf("count after one half-life = %v, want 4", got)
	}
	if got := c.add(0, now.Add(3*SolveHalfLife)); got != 1 {
		t.Errorf("count after three half-lives = %v, want 1", got)
	}
}

// Defaults must leave a busy shared address alone: 1000 solves per hour allow 8000 requests.
func TestDefaultEscalationSparesBusyNetworks(t *testing.T) {
	now := time.Now()
	c := solveCounter{last: now}
	for range 24 * 1000 {
		now = now.Add(time.Hour / 1000)
		if extra := escalationBits(c.add(1, now), DefaultEscalateAfter); extra != 0 {
			t.Fatalf("escalated by %d bits", extra)
		}
	}
}
