package rpc

import (
	"fmt"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// Errorf returns an error that answers an RPC with code. The handlers of chalkd and its plugins use
// it for their own decisions, such as refusing an argument. They wrap all other errors with
// fmt.Errorf. The format works like fmt.Errorf's, including %w.
func Errorf(code connect.Code, format string, args ...any) error {
	return &codedError{code: code, err: fmt.Errorf(format, args...)}
}

// Reasonf is Errorf with a reason, for a refusal that a client acts on. A client reads the reason
// with client.ReasonOf and must not match the message.
func Reasonf(code connect.Code, r reason.Reason, format string, args ...any) error {
	return &codedError{code: code, reason: r, err: fmt.Errorf(format, args...)}
}

// ReasonWith is Reasonf with metadata that a client may print or act on, such as the fence a node
// accepted. Keys are camelCase.
func ReasonWith(code connect.Code, r reason.Reason, metadata map[string]string, format string, args ...any) error {
	return &codedError{code: code, reason: r, metadata: metadata, err: fmt.Errorf(format, args...)}
}

// ConfigRefusedf is Reasonf for config that chalkd's own check refused. Like a refusal by the
// image's checks, it stands until the config or the image changes. It includes
// reason.ConfigRefusedMetadata, so a client that retries stops.
func ConfigRefusedf(code connect.Code, r reason.Reason, format string, args ...any) error {
	return &codedError{code: code, reason: r, metadata: reason.ConfigRefusedMetadata(), err: fmt.Errorf(format, args...)}
}

// codedError is an error with the code it answers an RPC with, and optionally a reason and
// metadata.
type codedError struct {
	code     connect.Code
	reason   reason.Reason
	metadata map[string]string
	err      error
}

func (e *codedError) Error() string { return e.err.Error() }

func (e *codedError) Unwrap() error { return e.err }

func (e *codedError) Code() connect.Code { return e.code }

func (e *codedError) ReasonDetail() (reason.Reason, map[string]string) { return e.reason, e.metadata }

// Coded is an error with a code of its own. It is a *connect.Error, an error from Errorf, or a
// flavor's domain error with a Code method.
type Coded interface {
	error
	Code() connect.Code
}

// Codes map domain errors without a code of their own to codes. Such errors come, for example, from
// packages that know nothing about RPCs.
type Codes []func(error) (connect.Code, bool)

// CodeFor returns an entry for Codes that maps errors of type T to code.
func CodeFor[T error](code connect.Code) func(error) (connect.Code, bool) {
	return func(err error) (connect.Code, bool) {
		_, ok := err.(T)
		return code, ok
	}
}

// Of returns the code of the first error in err's tree, depth first, that has one or that c maps.
// The outermost error wins, so a handler can set its own code when it wraps an error. If no error
// has a code, the node itself failed, and the code is CodeInternal. For a nil error it is 0.
func (c Codes) Of(err error) connect.Code {
	if err == nil {
		return 0
	}
	code := connect.CodeInternal
	firstIn(err, func(e error) bool {
		if ce, ok := e.(Coded); ok {
			code = ce.Code()
			return true
		}
		for _, f := range c {
			if cf, ok := f(e); ok {
				code = cf
				return true
			}
		}
		return false
	})
	return code
}

// firstIn returns the first error in err's tree, depth first, that match accepts, or nil.
func firstIn(err error, match func(error) bool) error {
	if err == nil || match(err) {
		return err
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return firstIn(u.Unwrap(), match)
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if found := firstIn(e, match); found != nil {
				return found
			}
		}
	}
	return nil
}

// Detailed is a coded error with details for the client, such as what to do next.
type Detailed interface {
	Coded
	Details() []*connect.ErrorDetail
}

// Error returns err in the form connect sends it. A handler's own *connect.Error is unchanged. An
// error from a peer, such as another node, keeps its code, message and details.
//
// Any other error gets the code from Of and its whole text. It also gets the details of the first
// error in its tree with that code. The reason and metadata of the first reason.Detailed error in
// the tree that has a reason are added as a nodev1.ReasonDetail.
//
// The conversion is needed because connect does not send the text of other errors, and turns a
// peer's error into CodeInternal without its message.
func (c Codes) Error(err error) *connect.Error {
	if ce, ok := err.(*connect.Error); ok {
		if !ce.IsRemote() {
			return ce
		}
		return withDetails(connect.NewError(ce.Code(), ce.Message()).WithCause(ce), ce.Details())
	}
	code := c.Of(err)
	ce := connect.NewError(code, err.Error()).WithCause(err)
	if d, ok := firstIn(err, func(e error) bool {
		d, ok := e.(Detailed)
		return ok && d.Code() == code
	}).(Detailed); ok {
		ce = withDetails(ce, d.Details())
	}
	if d, ok := firstIn(err, func(e error) bool {
		d, ok := e.(reason.Detailed)
		if !ok {
			return false
		}
		r, _ := d.ReasonDetail()
		return !r.IsZero()
	}).(reason.Detailed); ok {
		if detail, err := client.NewReasonDetail(d.ReasonDetail()); err == nil {
			ce = ce.WithDetail(detail)
		}
	}
	return ce
}

// withDetails returns ce with details added.
func withDetails(ce *connect.Error, details []*connect.ErrorDetail) *connect.Error {
	for _, d := range details {
		ce = ce.WithDetail(d)
	}
	return ce
}

// CodeOf returns the code that err answers an RPC with, like Codes.Of without domain errors. It is
// 0 for a nil error.
func CodeOf(err error) connect.Code { return Codes(nil).Of(err) }
