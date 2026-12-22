// Package simrand makes the random decisions of the simulator. Each decision depends only on the
// seed and on a stable name for the decision, such as "reboot/db-3#1/boot". It does not depend on
// how many numbers were drawn before. The order of goroutines therefore does not change a run's
// outcome, and removing one decision does not affect the others.
package simrand

import (
	"crypto/sha256"
	"encoding/binary"
	"time"
)

// uint64Of returns 64 random bits for key under seed.
func uint64Of(seed uint64, key string) uint64 {
	h := sha256.New()
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], seed)
	h.Write(b[:])
	h.Write([]byte(key))
	return binary.BigEndian.Uint64(h.Sum(nil))
}

// Decide returns a number in [0, 1) that depends only on seed and key. For an event with
// probability p, check Decide(seed, key) < p.
func Decide(seed uint64, key string) float64 {
	return float64(uint64Of(seed, key)>>11) / (1 << 53)
}

// Range is a range of durations, Min to Max inclusive.
type Range struct{ Min, Max time.Duration }

// Draw returns a duration from r for key under seed, at nanosecond resolution. It returns Min if
// Max is not greater than Min.
func (r Range) Draw(seed uint64, key string) time.Duration {
	if r.Max <= r.Min {
		return r.Min
	}
	return r.Min + time.Duration(uint64Of(seed, key)%uint64(r.Max-r.Min+1))
}
