package ociimage

import (
	"testing"
	"time"
)

// SetStallTimeout sets how long a layer's fetch waits for data from the registry, for the rest of
// the test.
func SetStallTimeout(t *testing.T, d time.Duration) {
	old := stallTimeout
	stallTimeout = d
	t.Cleanup(func() { stallTimeout = old })
}

// SetSourceTimeout sets how long a fetch of the manifest and the header waits for one source, for
// the rest of the test.
func SetSourceTimeout(t *testing.T, d time.Duration) {
	old := sourceTimeout
	sourceTimeout = d
	t.Cleanup(func() { sourceTimeout = old })
}

// SetFastRetries makes a source's fetch retry after a millisecond, for the rest of the test.
func SetFastRetries(t *testing.T) {
	old := retryBackoff
	retryBackoff.Duration = time.Millisecond
	t.Cleanup(func() { retryBackoff = old })
}

// Passable exports passable.
var Passable = passable

// Tail exports tail, which keeps the last max bytes of a stream's standard error.
func Tail(max int) interface {
	Write([]byte) (int, error)
	String() string
} {
	return &tailString{tail{max: max}}
}

type tailString struct{ tail }

func (t *tailString) String() string { return string(t.b) }
