package chalkd

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/reason"
)

// containerPathsUnder returns PathsUnder(root) for the container platform. The image's store is
// given in platform.Cmdline, and container-init writes a boot ID at each start of the container.
// The host's firmware variables, TPMs, measurements and security file system are not accessible.
func containerPathsUnder(root string) Paths {
	p := PathsUnder(root)
	absent := filepath.Join(root, "nonexistent")
	p.Cmdline, p.BootID = filepath.Join(root, platform.Cmdline), filepath.Join(root, platform.BootID)
	p.EFIVars, p.TPM, p.SecurityFS = filepath.Join(absent, "efivars"), filepath.Join(absent, "tpm"), filepath.Join(absent, "securityfs")
	p.EventLog = filepath.Join(absent, "event-log")
	return p
}

// containerRefusals are the procedures chalkd refuses on the container platform, where
// Server.Container is set. A container runs on its host's kernel and has no disk, firmware, boot
// loader or reboot of its own. Each entry says briefly what the procedure does and, where possible,
// what to do instead.
var containerRefusals = map[string]struct{ what, instead string }{
	nodev1connect.NodeServiceInstallProcedure:           {"install", "write the node's state with chalkctl node state"},
	nodev1connect.NodeServiceUpgradeProcedure:           {"upgrade", "run the new image's container from a new chalkctl node state instead"},
	nodev1connect.NodeServiceActivateImageProcedure:     {"image activation", "run the new image's container from a new chalkctl node state instead"},
	nodev1connect.NodeServiceDeactivateImageProcedure:   {"image deactivation", ""},
	nodev1connect.NodeServiceRollbackImageProcedure:     {"image rollback", "run the previous image's container instead"},
	nodev1connect.NodeServiceRebootProcedure:            {"reboot", "restart the container instead"},
	nodev1connect.NodeServiceEnrollSecureBootProcedure:  {"Secure Boot enrolment", ""},
	nodev1connect.NodeServiceSecureBootDriversProcedure: {"Secure Boot", ""},
	nodev1connect.NodeServiceResetVolumeProcedure:       {"volume reset", ""},
	nodev1connect.NodeServiceDisksProcedure:             {"disk listing", ""},
}

// refuseOnContainer returns an error if a container cannot serve the procedure.
func (s *Server) refuseOnContainer(procedure string) error {
	r, ok := containerRefusals[procedure]
	if !s.Container || !ok {
		return nil
	}
	hint := ""
	if r.instead != "" {
		hint = ": " + r.instead
	}
	return rpc.Reasonf(connect.CodeFailedPrecondition, reason.UnsupportedOnPlatform, "%s is unsupported on the container platform%s", r.what, hint)
}

// started returns when the container started, or the zero time on other platforms.
func (s *Server) started() time.Time { return containerStarted(s.Container, s.Paths.BootID) }

// containerStarted returns when the container started, which is when container-init wrote the boot
// ID at bootID. It returns the zero time on other platforms or without a boot ID.
func containerStarted(container bool, bootID string) time.Time {
	if !container {
		return time.Time{}
	}
	fi, err := os.Stat(bootID)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}

// thisBoot returns the journalctl arguments that select the current boot. That is --boot, except on
// the container platform. There the journal has the host's boot ID for every start, so the
// arguments select the entries since the container started. started comes from containerStarted.
func thisBoot(started time.Time) []string {
	if started.IsZero() {
		return []string{"--boot"}
	}
	return []string{fmt.Sprintf("--since=@%d.%06d", started.Unix(), started.Nanosecond()/1000)}
}
