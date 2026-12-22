package testwait_test

import (
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// Another package can use a bubble through the exported API. In it, a timer of an hour fires at
// once.
func TestBubbleFromOutside(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		start := time.Now()
		<-time.After(time.Hour)
		if got := time.Since(start); got != time.Hour {
			t.Errorf("an hour's timer took %v of virtual time", got)
		}
	})
}
