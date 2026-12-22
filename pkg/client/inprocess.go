package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
)

// InProcess returns a client that calls h in this process, for the node API and any other service
// of h. Requests and responses go through pipes, so a test in a synctest bubble does not wait for a
// socket. Like a network client, it sends fences and limits unary calls to CallTimeout.
func InProcess(h http.Handler) *Conn { return InProcessReaching(h, nil) }

// InProcessReaching is like InProcess, but calls reach before every request to decide whether the
// node can be reached. If reach returns an error, the request fails unsent, like a refused
// connection. If reach is nil, the node can always be reached.
func InProcessReaching(h http.Handler, reach func() error) *Conn {
	c := &Conn{callTimeout: CallTimeout}
	c.connect(&http.Client{Transport: handlerTransport{h, reach}}, "http://chalkd")
	return c
}

// handlerTransport runs the handler for each request in a goroutine. The bodies of the request and
// the response are streamed, so client and server streams work. reach, when set, is called before
// each request.
type handlerTransport struct {
	h     http.Handler
	reach func() error
}

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.reach != nil {
		if err := t.reach(); err != nil {
			if ce, ok := errors.AsType[*connect.Error](err); ok {
				// If err contains a coded error, connect returns only that and drops what wraps it.
				// Put Unsent inside.
				return nil, connect.NewError(ce.Code(), ce.Message()).WithCause(Unsent(err))
			}
			return nil, Unsent(err)
		}
	}
	// As in a real server, the handler's request ends when the client's request ends or when the
	// client closes the response body.
	hctx, hcancel := context.WithCancel(req.Context())
	orig := req
	req = req.WithContext(hctx)
	pr, pw := io.Pipe()
	w := &pipeWriter{header: http.Header{}, body: pw, ready: make(chan struct{})}
	go func() {
		// As in net/http's server, a handler that writes nothing answers 200 with an empty body.
		// The trailers must be complete before the client reads the end of the body. If the request
		// has ended, the body ends with its error, even when the handler returned because of it.
		defer func() {
			w.writeHeader(http.StatusOK)
			w.finish()
			pw.CloseWithError(req.Context().Err())
		}()
		t.h.ServeHTTP(w, req)
	}()
	select {
	case <-w.ready:
	case <-orig.Context().Done():
		hcancel()
		pr.CloseWithError(orig.Context().Err())
		return nil, orig.Context().Err()
	}
	// When the request ends, end a read of the body that is waiting for the handler. Closing the
	// body turns this off.
	stop := context.AfterFunc(req.Context(), func() { pw.CloseWithError(req.Context().Err()) })
	resp := &http.Response{
		Status: http.StatusText(w.status), StatusCode: w.status, Header: w.sent, Body: pipeBody{pr, stop, hcancel}, Request: orig,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Trailer: w.trailer, ContentLength: -1,
	}
	return resp, nil
}

// pipeBody is a response body. Close ends the handler's request, and the pipe is no longer closed
// when the client's request ends.
type pipeBody struct {
	*io.PipeReader
	stop   func() bool
	cancel context.CancelFunc
}

func (b pipeBody) Close() error {
	b.stop()
	b.cancel()
	return b.PipeReader.Close()
}

// pipeWriter is the handler's http.ResponseWriter. The header is copied when it is written, like a
// server sends it. The body goes into the pipe.
type pipeWriter struct {
	header http.Header
	body   *io.PipeWriter
	once   sync.Once
	ready  chan struct{}
	status int
	// sent is the header as written. trailer has the response's trailers and is filled when the
	// handler ends. The handler sets them in header, either with http.TrailerPrefix or under names
	// listed in a Trailer header.
	sent, trailer http.Header
}

func (w *pipeWriter) Header() http.Header { return w.header }

func (w *pipeWriter) WriteHeader(status int) { w.writeHeader(status) }

func (w *pipeWriter) writeHeader(status int) {
	w.once.Do(func() {
		w.status = status
		w.sent = w.header.Clone()
		w.trailer = http.Header{}
		for _, names := range w.sent.Values("Trailer") {
			for name := range strings.SplitSeq(names, ",") {
				w.trailer[http.CanonicalHeaderKey(strings.TrimSpace(name))] = nil
			}
		}
		close(w.ready)
	})
}

func (w *pipeWriter) Write(p []byte) (int, error) {
	w.writeHeader(http.StatusOK)
	return w.body.Write(p)
}

// Flush sends the header, like net/http's server. Written data needs no flush, because the pipe
// passes it on at once.
func (w *pipeWriter) Flush() { w.writeHeader(http.StatusOK) }

// finish copies the handler's trailers into the response before the body ends.
func (w *pipeWriter) finish() {
	for key, values := range w.header {
		switch {
		case strings.HasPrefix(key, http.TrailerPrefix):
			w.trailer[http.CanonicalHeaderKey(strings.TrimPrefix(key, http.TrailerPrefix))] = values
		case w.trailer != nil:
			if _, declared := w.trailer[key]; declared {
				w.trailer[key] = values
			}
		}
	}
}
