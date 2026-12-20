package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/poll"
)

// An interrupted delivery can leave a node reachable on its management
// network while the trial has broken the path to another service.
func TestResumeRequiresTrialCheck(t *testing.T) {
	l := newLab(t, "n1")
	store := &MemoryStore{}
	rec := l.deliverUntil(t, store, UntilDeliver, "n1")
	var out lines
	e := l.engineOf(&out)
	e.Store = store
	unreachable := errors.New("service unreachable")
	e.VerifyTrial = func(ctx context.Context, conn *client.Conn, node string) error {
		status, err := conn.Status(ctx, &nodev1.StatusRequest{})
		if err != nil {
			return err
		}
		if node != "n1" || status.GetTrial().GetVersion() != "v2" {
			return errors.New("unexpected trial")
		}
		return poll.Permanent{Err: unreachable}
	}
	_, err := resumeIn(t.Context(), e, Request{
		Kind: KindDeliver, Nodes: l.names(), Named: l.names(), All: l.names(),
		Resume: rec, Until: UntilConfirm, Try: time.Minute,
	})
	if !errors.Is(err, unreachable) {
		t.Fatalf("resume: %v\n%s", err, &out)
	}
	if n := l.nodes["n1"]; n.config != "v1" || n.trial != nil || n.called("ApplyConfig") != 1 {
		t.Errorf("expected rollback to v1, got %s, trial %v, calls %v", n.config, n.trial, n.calls)
	}
}

func TestLeaseLapsesDuringTrialCheck(t *testing.T) {
	l := newLab(t, "n1")
	e := l.engineOf(&lines{})
	lease := &switchLease{}
	e.Lease = lease
	e.VerifyTrial = func(context.Context, *client.Conn, string) error {
		lease.lapsed.Store(true)
		return nil
	}
	_, err := l.run(t.Context(), e, &MemoryStore{}, Request{
		Kind: KindDeliver, Nodes: l.names(), Named: l.names(), All: l.names(), Until: UntilConfirm, Try: time.Minute,
	})
	if n := l.nodes["n1"]; err == nil || n.called("ConfirmConfig") != 0 || n.trial == nil {
		t.Errorf("after lease expiry: %v, calls %v, trial %v", err, n.calls, n.trial)
	}
}

// A lost confirmation reply leaves nothing on trial. The node answers a
// second confirmation with any warnings from the first one.
type lostConfirmation struct {
	nodev1connect.NodeServiceClient
	replied *bool
}

func (c lostConfirmation) ConfirmConfig(ctx context.Context, req *nodev1.ConfirmConfigRequest) (*nodev1.ConfirmConfigResponse, error) {
	if *c.replied {
		return &nodev1.ConfirmConfigResponse{Warnings: []string{"staged copy missing"}}, nil
	}
	if _, err := c.NodeServiceClient.ConfirmConfig(ctx, req); err != nil {
		return nil, err
	}
	*c.replied = true
	return nil, errors.New("lost reply")
}

func TestTrialCheckPreservesWarningsAfterLostReply(t *testing.T) {
	l := newLab(t, "n1")
	var out lines
	e := l.engineOf(&out)
	var replied bool
	e.Dial = func(_ context.Context, name string) (*client.Conn, error) {
		conn, err := l.dial(name)
		if err == nil {
			conn.NodeServiceClient = lostConfirmation{conn.NodeServiceClient, &replied}
		}
		return conn, err
	}
	e.VerifyTrial = func(ctx context.Context, conn *client.Conn, node string) error {
		status, err := conn.Status(ctx, &nodev1.StatusRequest{})
		if err != nil {
			return err
		}
		if status.GetTrial() == nil {
			return poll.Permanent{Err: errors.New("no trial")}
		}
		return nil
	}
	_, err := l.run(t.Context(), e, &MemoryStore{}, Request{
		Kind: KindDeliver, Nodes: l.names(), Named: l.names(), All: l.names(), Until: UntilConfirm, Try: time.Minute,
	})
	if err != nil || !out.has("n1: staged copy missing") {
		t.Fatalf("repeat confirmation: %v\n%s", err, &out)
	}
}
