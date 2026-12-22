// Package rpc has what chalkd's own handlers and its flavors' handlers share for serving RPCs: the
// permission of a procedure, errors with codes and reasons, and the verified peer of a call.
package rpc

import (
	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/pki"
)

// Permission says in which modes a procedure may be called, which role it needs at least, and
// whether the console may call it. It also says whether the procedure changes the node. In normal
// mode, such a call must have a fencing token at least as new as the node's.
type Permission struct {
	Modes []nodev1.Mode
	Role  pki.Role
	// Console says whether the console may call the procedure on chalkd's local socket.
	Console Console
	// Fenced is set if the procedure changes the node or its cluster. In normal mode, chalkd admits
	// a call only with a fencing token at least as new as the node's, and stores a newer token
	// first. The handler calls FenceStill when it holds the lock that serialises its changes,
	// before it changes anything. The console's calls are not fenced.
	Fenced bool
	// Unfenced reports whether a request to a Fenced procedure changes nothing, such as a dry run.
	// chalkd admits such a request without checking or storing its token, and FenceStill accepts
	// it. If Unfenced is set, chalkd admits a call only after it has read the request.
	Unfenced func(req any) bool
}

// Console says whether the console may call a procedure. The console has no certificate, because
// chalkd serves it on a socket that only root can reach. It may call what a procedure's Permission
// grants it, whatever role the procedure needs.
type Console int

const (
	// ConsoleDenied does not let the console call the procedure.
	ConsoleDenied Console = iota
	// ConsoleAllowed lets the console call the procedure.
	ConsoleAllowed
	// ConsoleAction lets the console call the procedure if the image allows the console's actions.
	ConsoleAction
)

func (c Console) String() string {
	switch c {
	case ConsoleAllowed:
		return "allowed"
	case ConsoleAction:
		return "an action"
	}
	return "denied"
}

// These are the modes a procedure may be called in.
var (
	AnyMode         = []nodev1.Mode{nodev1.Mode_MODE_MAINTENANCE, nodev1.Mode_MODE_NORMAL}
	MaintenanceOnly = []nodev1.Mode{nodev1.Mode_MODE_MAINTENANCE}
	NormalOnly      = []nodev1.Mode{nodev1.Mode_MODE_NORMAL}
)
