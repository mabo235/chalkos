package chalkd

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// fenceAt formats the time the node accepted the token in f, for messages and metadata.
func fenceAt(f *fencefile.Record) string { return f.Accepted.UTC().Format(time.RFC3339) }

// fenceProto converts f to the form Status and Fence return.
func fenceProto(f *fencefile.Record) *nodev1.Fence {
	return &nodev1.Fence{Cluster: f.Cluster, Generation: f.Generation, Accepted: timestamppb.New(f.Accepted), Executor: f.Executor}
}

// fenceFile returns the path of the node's fence file on STATE.
func (s *Server) fenceFile() string { return filepath.Join(s.Paths.StateDir, fencefile.Path) }

// newFenceRecord returns the record of the token f, accepted at now, for the fence file.
func newFenceRecord(f client.Fence, now time.Time) fencefile.Record {
	return fencefile.Record{Cluster: f.Cluster, Generation: f.Generation, Accepted: now.UTC().Truncate(time.Second), Executor: f.Executor}
}

// staleFence returns the refusal of a call whose token f is older than stored.
func (s *Server) staleFence(f client.Fence, stored *fencefile.Record) error {
	return rpc.ReasonWith(connect.CodeFailedPrecondition, reason.StaleFence,
		map[string]string{"fence": f.String(), "accepted": stored.Token(), "acceptedAt": fenceAt(stored)},
		"fence %s is older than %s, which %s accepted at %s", f, stored.Token(), s.nodeName(), fenceAt(stored))
}

// heldFence returns the refusal of a call whose token f equals stored but comes from another
// executor, or from a call without an executor. It keeps two executors that took the same
// generation from both passing.
func (s *Server) heldFence(f client.Fence, stored *fencefile.Record) error {
	return rpc.ReasonWith(connect.CodeFailedPrecondition, reason.StaleFence,
		map[string]string{"fence": f.String(), "accepted": stored.Token(), "acceptedAt": fenceAt(stored)},
		"fence %s is held by %s, which %s accepted at %s; take a newer one", f, cmp.Or(stored.Executor, "an unnamed executor"), s.nodeName(), fenceAt(stored))
}

// fenceRequired returns the refusal of a call without a token when the node has the fence stored.
func (s *Server) fenceRequired(stored *fencefile.Record) error {
	return rpc.ReasonWith(connect.CodeFailedPrecondition, reason.FenceRequired,
		map[string]string{"accepted": stored.Token(), "acceptedAt": fenceAt(stored)},
		"%s accepted fence %s at %s; a change needs a fence of %s or newer, which chalkctl takes for every command and other clients take with NodeService.Fence",
		s.nodeName(), stored.Token(), fenceAt(stored), stored.Token())
}

// readFence reads the fence file, and returns nil if there is none. An unreadable file refuses
// every fenced call until the console clears it. If the image turns the console's actions off, the
// node must be reinstalled.
func (s *Server) readFence() (*fencefile.Record, error) {
	f, err := fencefile.Read(s.Paths.StateDir)
	if err != nil {
		if !s.ConsoleActions {
			return nil, rpc.Errorf(connect.CodeFailedPrecondition, "read the fence: %w; %s refuses every change until it is reinstalled from the installer, as its image turns off the console's action that removes %s", err, s.nodeName(), s.fenceFile())
		}
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "read the fence: %w; %s refuses every change until the console's \"Clear the fence\" action removes %s", err, s.nodeName(), s.fenceFile())
	}
	return f, nil
}

// admitFence decides whether a call that changes the node may run, by the token in its header. The
// token is "" if there is none. It returns the admitted token with its executor for fenceStill, or
// a zero value without a token.
//
//   - No token: admitted if the node has no fence, else refused with reason.FenceRequired.
//   - A newer token: stored and synced before the call runs. If that fails, the call is refused.
//   - An older token: refused with reason.StaleFence.
//   - The stored token: admitted only from the executor stored with it. Another executor, or a call
//     without one, is refused with reason.StaleFence.
//
// Only the generation orders tokens. A newer token of another cluster replaces the stored one,
// including its cluster.
func (s *Server) admitFence(token, executor string) (client.Fence, error) {
	s.fenceMu.Lock()
	defer s.fenceMu.Unlock()
	stored, err := s.readFence()
	if err != nil {
		return client.Fence{}, err
	}
	s.fence = stored
	if token == "" {
		if stored == nil {
			return client.Fence{}, nil
		}
		return client.Fence{}, s.fenceRequired(stored)
	}
	f, err := client.ParseFence(token)
	if err != nil {
		return client.Fence{}, rpc.Errorf(connect.CodeInvalidArgument, "the %s header: %w", client.FenceHeader, err)
	}
	f.Executor = executor
	switch {
	case stored != nil && f.Generation < stored.Generation:
		return client.Fence{}, s.staleFence(f, stored)
	case stored != nil && f.Generation == stored.Generation:
		if executor == "" || executor != stored.Executor {
			return client.Fence{}, s.heldFence(f, stored)
		}
		return f, nil
	}
	r := newFenceRecord(f, time.Now())
	if err := fencefile.Write(s.Paths.StateDir, r); err != nil {
		// The write may fail after the rename, when the new token is already in place. This call is
		// refused, and later calls are checked against the higher token, which is the safe
		// direction. If the file cannot be read now, the token read before is kept.
		if r, err := fencefile.Read(s.Paths.StateDir); err == nil && r != nil {
			s.fence = r
		}
		return client.Fence{}, rpc.Errorf(connect.CodeInternal, "store fence %s in %s on STATE: %w", f, fencefile.Path, err)
	}
	s.fence = &r
	return f, nil
}

// fenceStill checks again whether a call admitted earlier may still run. admitted is its token, or
// zero without one. It refuses if the node has since accepted a newer token. It also refuses if
// another executor now has the same token, which can happen after the console cleared the fence.
// The authorizer passes this check to the call as rpc.FenceStill.
//
// A call that waited while the console cleared the fence passes. Its token is not stored again, so
// the node has no fence until the next call with a token.
func (s *Server) fenceStill(admitted client.Fence) error {
	s.fenceMu.Lock()
	defer s.fenceMu.Unlock()
	switch cur := s.fence; {
	case cur == nil || cur.Generation < admitted.Generation:
		return nil
	case admitted.Generation == 0:
		return s.fenceRequired(cur)
	case cur.Generation == admitted.Generation:
		if cur.Executor != admitted.Executor {
			return s.heldFence(admitted, cur)
		}
		return nil
	default:
		return s.staleFence(admitted, cur)
	}
}

// clearFence removes the node's fence, even an unreadable one, so calls without a token are
// admitted again. Only the console may clear it.
func (s *Server) clearFence() error {
	s.fenceMu.Lock()
	defer s.fenceMu.Unlock()
	if err := os.Remove(s.fenceFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return rpc.Errorf(connect.CodeInternal, "clear the fence: %w", err)
	}
	if s.fence != nil {
		log.Printf("the console cleared the fence %s", s.fence.Token())
	} else {
		log.Printf("the console cleared the fence")
	}
	s.fence = nil
	return nil
}

// fenceStatus returns the fence for Status, or nil if the node has none.
func (s *Server) fenceStatus() (*nodev1.Fence, error) {
	s.fenceMu.Lock()
	defer s.fenceMu.Unlock()
	f, err := s.readFence()
	if err != nil || f == nil {
		return nil, err
	}
	return fenceProto(f), nil
}

// Fence returns the node's fence. The authorizer has already admitted and stored the call's token
// before Fence runs. With clear, Fence removes the fence, which only the console may do. The
// authorizer also admits a clear over the network, so a newer token in that call raises the fence
// before Fence refuses it.
func (s *Server) Fence(ctx context.Context, req *nodev1.FenceRequest) (*nodev1.FenceResponse, error) {
	if req.Clear {
		if !onConsole(ctx) {
			return nil, rpc.Errorf(connect.CodePermissionDenied, "only the console on %s's screen clears its fence", s.nodeName())
		}
		return &nodev1.FenceResponse{}, s.clearFence()
	}
	f, err := s.fenceStatus()
	if err != nil {
		return nil, err
	}
	return &nodev1.FenceResponse{Fence: f}, nil
}

// callFence returns the token and executor from a call's headers. They are empty if not set.
func callFence(ctx context.Context) (token, executor string) {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok {
		return "", ""
	}
	return info.RequestHeader().Get(client.FenceHeader), info.RequestHeader().Get(client.ExecutorHeader)
}

// installFence returns the fence that an install writes to the new STATE, taken from the installing
// call's token. The installed node then refuses older executors from its first boot. It is nil
// without a token.
func installFence(ctx context.Context) (*fencefile.Record, error) {
	token, executor := callFence(ctx)
	if token == "" {
		return nil, nil
	}
	f, err := client.ParseFence(token)
	if err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the %s header: %w", client.FenceHeader, err)
	}
	f.Executor = executor
	r := newFenceRecord(f, time.Now())
	return &r, nil
}
