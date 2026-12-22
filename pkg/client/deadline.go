package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect/v2"
)

// CallTimeout limits a unary call to a node when its context has no deadline. It is long enough for
// a slow but healthy node. Without it, a node that accepts a call and never answers would block
// chalkctl until Ctrl-C. It does not apply to streams.
const CallTimeout = 2 * time.Minute

type unboundedKey struct{}

// Unbounded marks ctx for calls that may take longer than CallTimeout, such as a drain or a config
// whose effects run on the node. Only ctx itself then limits them.
func Unbounded(ctx context.Context) context.Context {
	return context.WithValue(ctx, unboundedKey{}, true)
}

// errNoAnswer is the cause of a context that CallTimeout ended.
var errNoAnswer = errors.New("no answer within the call timeout")

// bounded applies CallTimeout to a unary call whose context has no deadline and is not Unbounded.
// If the timeout ends the call, the error says that the node did not answer.
func (c *Conn) bounded(next connect.ClientFunc) connect.ClientFunc {
	return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
		if _, ok := ctx.Deadline(); ok || c.callTimeout <= 0 || spec.StreamType != connect.StreamTypeUnary || ctx.Value(unboundedKey{}) != nil {
			return next(ctx, spec)
		}
		ctx, cancel := context.WithTimeoutCause(ctx, c.callTimeout, errNoAnswer)
		stream, err := next(ctx, spec)
		if err != nil {
			cancel()
			return nil, c.noAnswer(ctx, err)
		}
		return &boundedStream{ClientStream: stream, ctx: ctx, cancel: cancel, conn: c}, nil
	}
}

// noAnswer replaces err if CallTimeout ended the call. The node gets the deadline rounded down to
// whole milliseconds, so its own deadline_exceeded can arrive just before the call's context ends.
// The call has no other deadline, so that answer also means that CallTimeout ran out. A dial that
// timed out before it reached the node keeps its own error.
func (c *Conn) noAnswer(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, io.EOF) || context.Cause(ctx) != errNoAnswer && !(connect.CodeOf(err) == connect.CodeDeadlineExceeded && FromNode(err)) {
		return err
	}
	return connect.NewError(connect.CodeDeadlineExceeded, fmt.Sprintf("chalkd on %s did not answer within %s", c.endpoint, minutes(c.callTimeout))).WithCause(err)
}

// minutes formats whole minutes as, for example, 2m, and other durations as Go does.
func minutes(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return d.String()
}

// boundedStream is the stream of a unary call limited by CallTimeout.
type boundedStream struct {
	connect.ClientStream
	ctx    context.Context
	cancel context.CancelFunc
	conn   *Conn
}

func (s *boundedStream) SendHeaders() error {
	return s.conn.noAnswer(s.ctx, s.ClientStream.SendHeaders())
}

func (s *boundedStream) Send(msg any) error {
	return s.conn.noAnswer(s.ctx, s.ClientStream.Send(msg))
}

func (s *boundedStream) CloseSend() error {
	return s.conn.noAnswer(s.ctx, s.ClientStream.CloseSend())
}

func (s *boundedStream) Receive(msg any) error {
	return s.conn.noAnswer(s.ctx, s.ClientStream.Receive(msg))
}

func (s *boundedStream) Close() error {
	defer s.cancel()
	return s.ClientStream.Close()
}
