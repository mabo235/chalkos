package client

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// MaxBusyWait limits how long ApplyConfigWaiting keeps retrying while a node's delivery check says
// that it is busy.
const MaxBusyWait = 2 * time.Minute

// ConfigApplier is the part of a Conn that ApplyConfigWaiting needs.
type ConfigApplier interface {
	ApplyConfig(ctx context.Context, req *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error)
}

// Busy reports whether a node refused a delivery because its image's delivery check found it too
// busy (chalkos.dev/DELIVERY_BUSY). It also returns how long to wait before the next attempt.
func Busy(err error) (time.Duration, bool) {
	r, md := ReasonOf(err)
	if r != reason.DeliveryBusy {
		return 0, false
	}
	after, perr := time.ParseDuration(md["retryAfter"])
	if perr != nil || after <= 0 {
		after = time.Second
	}
	return after, true
}

// ApplyConfigWaiting delivers req through conn. While the node's delivery check answers that it is
// busy, it tries again after the delay given by the node, for at most MaxBusyWait in total. Before
// each wait it calls waiting with the reason. It returns the last answer, which is the refusal if
// the node stayed busy.
func ApplyConfigWaiting(ctx context.Context, conn ConfigApplier, req *nodev1.ApplyConfigRequest, waiting func(why string, after time.Duration)) (*nodev1.ApplyConfigResponse, error) {
	until := time.Now().Add(MaxBusyWait)
	for {
		resp, err := conn.ApplyConfig(ctx, req)
		after, busy := Busy(err)
		if !busy || time.Now().Add(after).After(until) {
			return resp, err
		}
		why := err.Error()
		if ce, ok := errors.AsType[*connect.Error](err); ok {
			why = ce.Message()
		}
		waiting(why, after)
		select {
		case <-time.After(after):
		case <-ctx.Done():
			return nil, errors.Join(err, ctx.Err())
		}
	}
}
