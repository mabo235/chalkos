package diagnostics

import (
	"context"
	"io"
	"time"
)

// Run is a diagnostic's command line with the privileges and the time limit of its process.
type Run struct {
	// Name is the name of the diagnostic. It becomes part of the unit's name.
	Name         string
	Argv         []string
	Capabilities []string
	Groups       []string
	Timeout      time.Duration
	// NetworkNamespace is the name below NamespaceDir of the network namespace that the run joins.
	// It is empty for the host's network.
	NetworkNamespace string
}

// Exit says how a run ended. If Stopped is empty, the program exited with the status Code.
// Otherwise Stopped says what ended it.
type Exit struct {
	Code    int
	Stopped string
}

// Values of Exit.Stopped that the runner and chalkd set. Other values are systemd's result of the
// unit, such as signal.
const (
	StoppedTimeout     = "timeout"
	StoppedOutputLimit = "output-limit"
)

// Runner runs a diagnostic. It writes the output to stdout and stderr as it arrives, from two
// goroutines. When ctx ends, it stops the run and returns ctx's error. The runner does not limit
// the output. The caller must cancel ctx when its writers reach MaxOutput. Tests replace the
// runner.
type Runner interface {
	Run(ctx context.Context, r Run, stdout, stderr io.Writer) (Exit, error)
}
