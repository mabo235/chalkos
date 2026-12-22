package client

import (
	"errors"
	"net"
	"net/url"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Hints has the facts that Describe can add to the error of a call to a node.
type Hints struct {
	// Credentials describes what the call authenticated with, such as "the client file ops.json",
	// and Role is the role it grants. Both are used for a permission refusal and may be empty.
	Credentials string
	Role        pki.Role
	// Client is the calling program, such as chalkctl, and Release its release. Both are used when
	// the node does not implement a call, and may be empty.
	Client, Release string
}

// Describe rewords err, the error of a call to a node, for an operator, on one line. It drops
// connect's code prefix from the first *connect.Error in err. An error from the node keeps the
// node's message. An error from the client, such as a failure to reach the node, says what failed
// without net/http's request line.
//
// Describe then adds a hint for some errors:
//
//   - the node could not be reached: ask whether chalkd runs there;
//   - permission denied: name the role that the credentials grant;
//   - method not implemented: say that the two programs may be of different releases.
//
// The result wraps err, so its code and reason can still be read. Any error without a
// *connect.Error is returned unchanged.
func Describe(err error, h Hints) error {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return err
	}
	text := ce.Message()
	if !answered(ce) {
		text = clientCause(ce)
	}
	text += hint(ce, h)
	msg := err.Error()
	if !strings.Contains(msg, ce.Error()) {
		return err
	}
	return &described{msg: strings.Replace(msg, ce.Error(), text, 1), err: err}
}

// described is an error with the text from Describe.
type described struct {
	msg string
	err error
}

func (d *described) Error() string { return d.msg }

func (d *described) Unwrap() error { return d.err }

// clientCause returns the cause of ce, an error made on the client. It strips the code and request
// line that connect and net/http put around it.
func clientCause(ce *connect.Error) string {
	var err error = ce
	for {
		switch e := err.(type) {
		case *connect.Error:
			// If connect only wraps an error, it uses the text of the cause. An error with a text
			// of its own, such as that of a timed-out call, keeps it.
			cause := e.Unwrap()
			if cause == nil || e.Message() != cause.Error() {
				return e.Message()
			}
			err = cause
		case *url.Error:
			err = e.Err
		default:
			return err.Error()
		}
	}
}

// hint returns the text that Describe adds to ce, starting with "; ", or an empty string.
func hint(ce *connect.Error, h Hints) string {
	switch ce.Code() {
	case connect.CodePermissionDenied:
		if answered(ce) && h.Credentials != "" && h.Role != "" {
			return "; " + h.Credentials + " grants the " + string(h.Role) + " role"
		}
	case connect.CodeUnimplemented:
		if h.Client != "" {
			release := ""
			if h.Release != "" {
				release = ", " + h.Release
			}
			return "; the node's chalkd may belong to another release than this " + h.Client + release + ": use the " + h.Client + " of the node's release"
		}
	}
	if op, ok := errors.AsType[*net.OpError](ce); ok && !answered(ce) && op.Op == "dial" {
		return "; is chalkd running there, and does the address reach it?"
	}
	return ""
}
