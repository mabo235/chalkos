package client

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
)

// FenceHeader has a call's fencing token, such as "lab/43". ExecutorHeader has its sender, such as
// "chalkctl/alice@x1#3f9a", which tells two executors of the same generation apart. If a token
// equals the one a node has stored, the node accepts it only from the executor stored with it.
const (
	FenceHeader    = "Chalkos-Fence"
	ExecutorHeader = "Chalkos-Executor"
)

// Fence is a fencing token: the cluster of a run, its generation and the executor that sends it. A
// higher generation is newer. A node refuses changes from calls whose token is older than the
// newest it has accepted. A run that another executor took over therefore stops at its next call.
type Fence struct {
	Cluster    string
	Generation uint64
	Executor   string
}

// String returns the token in the form of FenceHeader: cluster/generation.
func (f Fence) String() string { return f.Cluster + "/" + strconv.FormatUint(f.Generation, 10) }

// ParseFence parses a token written by String. The cluster is the text before the last slash. The
// generation is a number of at least 1.
func ParseFence(token string) (Fence, error) {
	i := strings.LastIndexByte(token, '/')
	if i <= 0 {
		return Fence{}, fmt.Errorf("fencing token %q is not CLUSTER/GENERATION", token)
	}
	gen, err := strconv.ParseUint(token[i+1:], 10, 64)
	if err != nil || gen == 0 {
		return Fence{}, fmt.Errorf("fencing token %q has no generation of 1 or more", token)
	}
	return Fence{Cluster: token[:i], Generation: gen}, nil
}

type fenceKey struct{}

// WithFence returns a context whose calls send the token and executor of f in their headers.
// Contexts derived from it do the same. A node ignores them on calls that change nothing.
func WithFence(ctx context.Context, f Fence) context.Context {
	return context.WithValue(ctx, fenceKey{}, f)
}

// FenceOf returns the fence of ctx, and false if it has none.
func FenceOf(ctx context.Context) (Fence, bool) {
	f, ok := ctx.Value(fenceKey{}).(Fence)
	return f, ok
}

// SetFence sets the fence for calls whose context has none. This helps a caller that has
// connections to nodes of several clusters, each with its own token.
func (c *Conn) SetFence(f Fence) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fence = &f
}

// fenced sets the headers from the fence of a call's context, or else from the Conn's fence.
func (c *Conn) fenced(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		f, ok := FenceOf(ctx)
		if !ok {
			c.mu.Lock()
			if c.fence != nil {
				f, ok = *c.fence, true
			}
			c.mu.Unlock()
		}
		if ok {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				info.RequestHeader().Set(FenceHeader, f.String())
				if f.Executor != "" {
					info.RequestHeader().Set(ExecutorHeader, f.Executor)
				}
			}
		}
		return next(ctx, spec)
	}
}
