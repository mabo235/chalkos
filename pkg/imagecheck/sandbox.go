package imagecheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	checkv1 "github.com/chalkos-dev/chalkos/pkg/api/check/v1"
	"github.com/chalkos-dev/chalkos/pkg/command"
)

// Sandbox runs an image's checker as the transient oneshot unit chalkos-check.service. The image's
// store is bound read-only over /nix/store, so the checker, its renderers and checks, and all
// programs they use come from the image. No other programs can run. The unit:
//   - runs as a dynamic user without capabilities, devices or network, with the properties of
//     command.Hardened. It cannot access STATE or /var, so it cannot read a Secret's value. Checks
//     may open netlink sockets in their own user and network namespace, which nft --check needs, but
//     cannot create other namespaces;
//   - runs the checker as Public/chalkd. This is an empty file on the running system, over which the
//     image's chalkd is bound. It is needed because systemd-run looks for the program on the running
//     system, whose store does not have the image's paths. systemd runs the program after the unit's
//     mounts are in place;
//   - reads its input from Dir/input and writes its result to Dir/result. systemd opens both before
//     the unit runs;
//   - requests facts on Public/facts.sock. This is an empty file, over which the socket
//     Dir/facts.sock is bound inside the unit only;
//   - is limited to Memory and Timeout, for the checker and its renderers together, and to files of
//     MaxResult.
//
// Dir is chalkd's directory for the check. Only root can access it, so other users of the node
// cannot access the socket, the input or the result. Public has the empty files that the unit binds
// over. Other users can run or open them, but that has no effect.
type Sandbox struct {
	Dir     string
	Public  string
	Memory  string
	Timeout time.Duration
}

// Unit is the unit in which the checker runs. chalkd runs one check at a time, under its config
// lock.
const Unit = "chalkos-check.service"

// MaxResult limits the size of the checker's result and of every file that it or its renderers
// write. The result has the config with its defaults, which was delivered within chalkd's message
// limit of 4 MiB. An output's files can have up to 16 MiB.
const MaxResult = 32 << 20

// stopMargin is how much longer than the unit's timeout chalkd waits for systemd-run.
const stopMargin = 10 * time.Second

// DefaultSandbox returns the sandbox for a node, with chalkd's directory dir, 512 MiB of memory and
// two minutes.
func DefaultSandbox(dir string) Sandbox {
	return Sandbox{Dir: dir, Public: "/run/chalkos-check", Memory: "512M", Timeout: 2 * time.Minute}
}

// properties are the unit's properties: those of command.Hardened and some of its own.
var properties = append(slices.Clone(command.Hardened),
	"--property=DynamicUser=yes",
	"--property=CapabilityBoundingSet=",
	"--property=AmbientCapabilities=",
	// Renderers write the files of each output below /tmp first. An output can have up to 16 MiB.
	"--property=TemporaryFileSystem=/tmp:size=128M,mode=1777",
	"--property=PrivateDevices=yes",
	"--property=PrivateNetwork=yes",
	"--property=IPAddressDeny=any",
	"--property=RestrictNamespaces=user net",
	"--property=RestrictAddressFamilies=AF_UNIX AF_NETLINK",
	// The ESP needs no entry, because only root can access it (umask=0077). Images have no /boot.
	"--property=InaccessiblePaths=-/state -/var",
	"--property=MemorySwapMax=0",
	fmt.Sprintf("--property=LimitFSIZE=%d", MaxResult),
	"--property=DefaultDependencies=no",
)

// unitArgs returns the systemd-run command line that runs the checker of img.
func (s Sandbox) unitArgs(img Image) []string {
	args := append([]string{"systemd-run", "--quiet", "--service-type=oneshot", "--unit=" + Unit}, properties...)
	checker, socket := filepath.Join(s.Public, "chalkd"), filepath.Join(s.Public, "facts.sock")
	return append(args,
		"--property=BindReadOnlyPaths="+img.Store+":/nix/store",
		"--property=BindReadOnlyPaths="+img.Checker+":"+checker,
		// The checker is the only program outside the store that may run.
		"--property=ExecPaths="+checker,
		"--property=BindPaths="+filepath.Join(s.Dir, "facts.sock")+":"+socket,
		"--property=MemoryMax="+s.Memory,
		fmt.Sprintf("--property=TimeoutStartSec=%dms", s.Timeout.Milliseconds()),
		"--property=StandardInput=file:"+filepath.Join(s.Dir, "input"),
		"--property=StandardOutput=truncate:"+filepath.Join(s.Dir, "result"),
		"--property=StandardError=journal",
		"--", checker, "check", "--system", img.System, "--facts", socket,
	)
}

// Run runs the checker of img with the input in and the facts f.
func (s Sandbox) Run(ctx context.Context, img Image, in *checkv1.Input, f Facts) (*checkv1.Result, error) {
	for _, dir := range []struct {
		path string
		mode os.FileMode
	}{{s.Dir, 0o700}, {s.Public, 0o755}} {
		if err := os.RemoveAll(dir.path); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(dir.path, dir.mode); err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir.path)
	}
	input, err := protojson.Marshal(in)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "input"), input, 0o600); err != nil {
		return nil, err
	}
	// systemd truncates the result and keeps its mode, so only root can access it.
	if err := os.WriteFile(filepath.Join(s.Dir, "result"), nil, 0o600); err != nil {
		return nil, err
	}
	// systemd-run needs a file here to find. The unit binds the image's checker and the socket over
	// these files.
	if err := os.WriteFile(filepath.Join(s.Public, "chalkd"), nil, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(s.Public, "facts.sock"), nil, 0o600); err != nil {
		return nil, err
	}
	sock := filepath.Join(s.Dir, "facts.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	// The checker's user connects through the bind mount. Other users cannot get into Dir.
	if err := os.Chmod(sock, 0o666); err != nil {
		l.Close()
		return nil, err
	}
	stop := ServeFacts(l, f)
	defer stop()
	// If a crashed chalkd left the unit behind, systemd-run could not start a new one.
	command.StopUnit(Unit)
	waitCtx, cancel := context.WithTimeout(ctx, s.Timeout+stopMargin)
	defer cancel()
	_, err = command.Run(waitCtx, s.unitArgs(img), nil, command.MaxOutput, command.Manager)
	if err := failed(waitCtx, err); err != nil {
		return nil, err
	}
	data, err := readResult(filepath.Join(s.Dir, "result"))
	if err != nil {
		return nil, err
	}
	res := &checkv1.Result{}
	if err := protojson.Unmarshal(data, res); err != nil {
		return nil, fmt.Errorf("the image's checker answered no result: %w", err)
	}
	return res, nil
}

// readResult reads the result at path. It refuses more than MaxResult bytes, which LimitFSIZE
// already prevents the checker from writing.
func readResult(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxResult+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxResult {
		return nil, fmt.Errorf("the image's checker answered more than %d bytes", MaxResult)
	}
	return data, nil
}

// failed returns the error of a checker that did not succeed: the unit's result or exit status, the
// error of systemd-run, or the timeout. It resets a unit that failed or timed out.
func failed(waitCtx context.Context, err error) error {
	if waitCtx.Err() != nil {
		command.StopUnit(Unit)
		return fmt.Errorf("the image's checker did not finish: %w", waitCtx.Err())
	}
	exit, ok := errors.AsType[*command.Error](err)
	if err == nil || !ok {
		return err
	}
	status := exit.Status
	if _, s, ok := command.FailedUnit(Unit); ok {
		status = s
	}
	return fmt.Errorf("the image's checker failed (%s); see the journal of %s", status, Unit)
}
