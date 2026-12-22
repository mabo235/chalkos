package flavor

import (
	"errors"
	"strings"
)

// NodeError is an error about the node Node. Its message contains the node's name once. The name
// replaces <node> in Err's message, or else comes before it, unless Named is set. Unwrap keeps
// Err's connect code reachable, which decides whether another node is tried.
type NodeError struct {
	Node string
	Err  error
	// Named means that Err's message already has the node's name.
	Named bool
	// Refused means that the node's config was refused, either by the client's checks against the
	// image's schemas and rules or by the node. A dry run counts this separately from failures
	// before the config was checked, for example because the node is unreachable or has a config on
	// trial.
	Refused bool
}

func (e *NodeError) Error() string {
	msg := strings.ReplaceAll(e.Err.Error(), "<node>", e.Node)
	if e.Named {
		return msg
	}
	return e.Node + ": " + msg
}

func (e *NodeError) Unwrap() error { return e.Err }

// Named returns err as an error about the node called name. If err is nil or already has the node's
// name, it is returned unchanged. Otherwise it is wrapped in a NodeError.
func Named(name string, err error) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*NodeError](err); ok && e.Node == name {
		return err
	}
	return &NodeError{Node: name, Err: err}
}

// Unnamed returns err without the name that a NodeError puts first. It is for messages that already
// mention the node called name before err.
func Unnamed(name string, err error) error {
	if e, ok := err.(*NodeError); ok && e.Node == name && !e.Named {
		return e.Err
	}
	return err
}
