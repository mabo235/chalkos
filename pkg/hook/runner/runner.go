// The comments // --8<-- mark the section the docs include.

package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/command"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// Program is one call of a hook program.
type Program struct {
	// Name is the name of the hook and CallID the ID of the call. Both are part of the unit's name.
	Name, CallID string
	Argv         []string
	// Sandbox has the hook's own service settings, which are added to command.Hardened.
	Sandbox map[string]any
	Env     map[string]string
	// Store, when set, is the store of the image staged in the inactive slot. The unit sees it as
	// /nix/store instead of the running image's.
	Store   string
	Timeout time.Duration
	Stdin   []byte
	// Materials, when set, is the directory of the materials that the hook is granted. The unit
	// loads them as its credentials material_<material>.<file>.
	Materials string
}

// Runner runs a program and writes its standard error to stderr as it arrives.
type Runner interface {
	Run(ctx context.Context, p Program, stderr io.Writer) (stdout []byte, err error)
}

// Systemd runs each program as a transient unit with systemd-run. Its standard output is limited to
// command.MaxOutput.
type Systemd struct{}

func (s Systemd) Run(ctx context.Context, p Program, stderr io.Writer) ([]byte, error) {
	runFor := p.Timeout
	if d, ok := ctx.Deadline(); ok {
		runFor = min(runFor, max(time.Until(d), time.Millisecond))
	}
	unit, err := unitName(p)
	if err != nil {
		return nil, err
	}
	args, err := s.argv(p, unit, runFor)
	if err != nil {
		return nil, err
	}
	// When the caller gives up, systemd-run is killed, but the unit would keep running until
	// RuntimeMaxSec.
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		stopUnit(unit)
		close(stopped)
	})
	// This uses the system bus, like command facts. On the manager's private socket, systemd-run
	// --pipe --wait fails to start the unit ("Invalid request descriptor"). Hooks only run once the
	// node serves its API, and the bus is running by then.
	out, err := command.RunTo(ctx, args, p.Stdin, command.MaxOutput, stderr)
	if !stop() {
		<-stopped
	}
	return out, err
}

// stopUnit stops a unit. Tests replace it.
var stopUnit = command.StopUnit

var (
	unitPart = regexp.MustCompile(`^[a-z0-9-]+$`)
	setting  = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
)

// unitName returns chalkos-hook-<hook>-<call ID>-<random>.service. The caller chooses the call ID,
// so the random part is needed to distinguish two calls with the same ID.
func unitName(p Program) (string, error) {
	switch {
	case !unitPart.MatchString(p.Name):
		return "", fmt.Errorf("the hook name %q does not match %s", p.Name, unitPart)
	case !unitPart.MatchString(p.CallID):
		return "", fmt.Errorf("the call ID %q does not match %s", p.CallID, unitPart)
	}
	b := make([]byte, 4)
	rand.Read(b)
	return "chalkos-hook-" + p.Name + "-" + p.CallID + "-" + hex.EncodeToString(b) + ".service", nil
}

// Floor has the properties of every hook unit that come after command.Hardened and before the
// hook's own sandbox. They allow no capabilities and no devices. /tmp is private, and an empty
// read-only tmpfs hides STATE.
//
// A hook's sandbox may widen these settings:
//
//   - a later value of a bool or of DevicePolicy replaces the one here;
//   - capabilities in the sandbox's CapabilityBoundingSet are added to the empty set;
//   - a hook that needs files on STATE binds them back with BindReadOnlyPaths, or with BindPaths to
//     write them. That is why STATE is hidden by a tmpfs: systemd cannot bind a path below an
//     InaccessiblePaths= path.
var Floor = []string{
	"--property=PrivateTmp=yes",
	"--property=CapabilityBoundingSet=",
	"--property=AmbientCapabilities=",
	"--property=DevicePolicy=closed",
	"--property=TemporaryFileSystem=" + storage.StateDir + ":ro",
}

// argv returns the command line that runs p as the transient unit for at most runFor.
func (Systemd) argv(p Program, unit string, runFor time.Duration) ([]string, error) {
	// --8<-- [start:order]
	// --expand-environment=no stops systemd from expanding $ in the program's arguments, which may
	// be meant for a shell.
	args := append([]string{"systemd-run", "--pipe", "--wait", "--quiet", "--collect", "--expand-environment=no", "--unit=" + unit}, command.Hardened...)
	args = append(args, Floor...)
	for _, k := range slices.Sorted(maps.Keys(p.Sandbox)) {
		if !setting.MatchString(k) {
			return nil, fmt.Errorf("the sandbox setting %q is no systemd setting's name", k)
		}
		v, err := propertyValue(p.Sandbox[k])
		if err != nil {
			return nil, fmt.Errorf("the sandbox setting %s: %w", k, err)
		}
		args = append(args, "--property="+k+"="+v)
	}
	// --8<-- [end:order]
	if p.Materials != "" {
		args = append(args, "--property=LoadCredential=material:"+p.Materials)
	}
	// RuntimeMaxSec stops the unit even if chalkd no longer waits for it.
	args = append(args, fmt.Sprintf("--property=RuntimeMaxSec=%dms", runFor.Milliseconds()))
	argv := p.Argv
	if p.Store != "" {
		// systemd-run looks for the program on the node, so the command uses the store's path
		// there.
		args = append(args, "--property=BindReadOnlyPaths="+p.Store+":/nix/store", "--property=ExecPaths="+p.Store)
		if command.InStore(argv[0]) {
			program, err := command.ResolveInStore(p.Store, argv[0])
			if err != nil {
				return nil, err
			}
			argv = append([]string{program}, argv[1:]...)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p.Env)) {
		args = append(args, "--setenv="+k+"="+p.Env[k])
	}
	return append(append(args, "--"), argv...), nil
}

// propertyValue formats the value of a sandbox setting for systemd-run: a bool as yes or no, a
// number in decimal, and a list with spaces between its items.
func propertyValue(v any) (string, error) {
	var s string
	switch v := v.(type) {
	case string:
		s = v
	case bool:
		s = map[bool]string{true: "yes", false: "no"}[v]
	case float64:
		s = strconv.FormatFloat(v, 'f', -1, 64)
	case int:
		s = strconv.Itoa(v)
	case []string:
		s = strings.Join(v, " ")
	case []any:
		items := make([]string, len(v))
		for i, e := range v {
			str, ok := e.(string)
			if !ok {
				return "", fmt.Errorf("a list may hold strings alone, not %T", e)
			}
			items[i] = str
		}
		s = strings.Join(items, " ")
	default:
		return "", fmt.Errorf("a %T is neither a string, a number, a bool nor a list of strings", v)
	}
	if strings.ContainsAny(s, "\n\x00") {
		return "", fmt.Errorf("the value holds a newline or NUL")
	}
	return s, nil
}
