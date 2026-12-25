package core

import (
	"math"
	"math/bits"
	"sync"
	"time"
)

// SolveHalfLife is the time in which the solve count of an idle IP block halves,
// which lowers its escalation by one bit.
const SolveHalfLife = time.Hour

// solveCounter is an exponentially decaying count of solved challenges.
type solveCounter struct {
	mu    sync.Mutex
	count float64
	last  time.Time
}

func (c *solveCounter) add(n float64, now time.Time) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elapsed := now.Sub(c.last); elapsed > 0 {
		c.count *= math.Exp2(-float64(elapsed) / float64(SolveHalfLife))
		c.last = now
	}
	c.count += n
	return c.count
}

// escalationBits returns the extra difficulty after solves recent solves:
// one bit once they reach after, and one more for each doubling.
func escalationBits(solves float64, after int) int {
	if after <= 0 {
		return 0
	}
	return bits.Len64(uint64(solves) / uint64(after))
}
