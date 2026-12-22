package imagecheck

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/check/v1/checkv1connect"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// maxFactRequest limits a request for a fact. Its input has the config twice, the next and the old
// one, with their defaults. Each was delivered within chalkd's message limit of 4 MiB.
const maxFactRequest = 32 << 20

// ServeFacts serves f to a checker on l in the background until the returned function is called. If
// a fact cannot be loaded, the answer is its error, and the checker's rule reports it like any fact
// that cannot be loaded. Calls to f are made one at a time.
func ServeFacts(l net.Listener, f Facts) (stop func()) {
	mux := http.NewServeMux()
	server := connect.NewServer()
	checkv1connect.RegisterFactsServiceHandler(server, &factsHandler{f: f})
	// The checker does not compress requests. Refuse compressed ones, so that chalkd never has to
	// decompress a request up to the limit.
	connecthttp.Mount(mux, server, connecthttp.WithReadMaxBytes(maxFactRequest), connecthttp.WithCompressors())
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Serve(l)
	}()
	return func() {
		srv.Close()
		<-done
	}
}

// factsHandler serves one fact at a time. A checker may use several connections at once, but the
// facts that chalkd loads are not safe for concurrent use.
type factsHandler struct {
	mu sync.Mutex
	f  Facts
}

func (h *factsHandler) Fact(_ context.Context, req *checkv1.FactRequest) (*checkv1.FactResponse, error) {
	var input any
	if err := jsonfile.DecodeExact([]byte(req.GetInput()), &input); err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "the fact's input: %v", err).WithCause(err)
	}
	obj, ok := input.(map[string]any)
	if !ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, "the fact's input is no JSON object")
	}
	h.mu.Lock()
	v, err := h.f.Fact(req.GetName(), obj)
	h.mu.Unlock()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error()).WithCause(err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	return &checkv1.FactResponse{Value: string(data)}, nil
}

// RemoteFacts gets the facts of a check from the socket on which chalkd serves them.
type RemoteFacts struct {
	ctx    context.Context
	client checkv1connect.FactsServiceClient
}

// DialFacts returns the facts that chalkd serves on the Unix socket at path.
func DialFacts(ctx context.Context, path string) *RemoteFacts {
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	// Facts have no size limit. connect would otherwise refuse one over 4 MiB.
	transport := connecthttp.NewTransport(hc, "http://facts", connecthttp.WithReadMaxBytes(0))
	return &RemoteFacts{ctx: ctx, client: checkv1connect.NewFactsServiceClient(connect.NewClient(transport))}
}

// For returns the facts for a check of next against old. Both include their defaults, and command
// facts read them in the form that rules see. Each fact is requested from chalkd once.
func (r *RemoteFacts) For(next, old config.Redacted) rules.Facts {
	return &remoteInput{r: r, input: rules.FactInput(next, old), loaded: map[string]loaded{}}
}

type remoteInput struct {
	r      *RemoteFacts
	input  map[string]any
	loaded map[string]loaded
}

type loaded struct {
	value any
	err   error
}

// Fact requests the fact name from chalkd when a rule first reads it. An error from chalkd has only
// the message, without connect's code, so that it looks like the error of a fact that was loaded
// locally.
func (ri *remoteInput) Fact(name string) (any, error) {
	if l, ok := ri.loaded[name]; ok {
		return l.value, l.err
	}
	v, err := ri.ask(name)
	ri.loaded[name] = loaded{v, err}
	return v, err
}

func (ri *remoteInput) ask(name string) (any, error) {
	input, err := json.Marshal(ri.input)
	if err != nil {
		return nil, err
	}
	resp, err := ri.r.client.Fact(ri.r.ctx, &checkv1.FactRequest{Name: name, Input: string(input)})
	if err != nil {
		if ce, ok := errors.AsType[*connect.Error](err); ok {
			return nil, errors.New(ce.Message())
		}
		return nil, err
	}
	var v any
	if err := jsonfile.DecodeExact([]byte(resp.GetValue()), &v); err != nil {
		return nil, err
	}
	return v, nil
}
