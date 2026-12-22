package command

import (
	"context"
	"strings"
	"time"
)

// Manager is the environment variable that makes systemd-run and systemctl use the private socket
// of systemd's manager. chalkd renders before sysinit.target, when the system bus is not running
// yet.
const Manager = "DBUS_SYSTEM_BUS_ADDRESS=unix:path=/run/systemd/private"

// StoreOnly are the properties of a transient unit that may only run programs from the store. Files
// on any other file system cannot be executed in the unit's mount namespace.
var StoreOnly = []string{"--property=NoExecPaths=/", "--property=ExecPaths=/nix/store"}

// Hardened are the properties that all transient units share that run an image's programs:
// renderers, checks and validators, diagnostics, command facts and the image checker. Each sandbox
// adds its own user, capabilities, devices, network, namespaces, memory limit and further hidden
// paths.
//   - The system is read-only, only programs from the store run, and nothing gains privileges.
//   - Kernel tunables, modules, logs, control groups, the clock and the hostname are protected.
//     Other users' processes are invisible. Realtime scheduling, personality changes and writable
//     executable memory are refused.
//   - Only the system calls of systemd's set @system-service are allowed. It includes calls for
//     files, sockets, processes, signals, timers, IPC and key rings. It also includes unshare and
//     setns, which a check needs for unshare --map-root-user --net. It excludes mounts, module
//     loading, the clock, raw I/O, reboot, swap, tracing, BPF and seccomp. A refused call fails
//     with EPERM, so the program gets an error and no signal.
//   - /run/chalkos is an empty read-only tmpfs. This hides everything that chalkd and the image's
//     flavor keep there, such as the config, credentials and keys. A sandbox binds back what it
//     needs, such as a renderer's $OUT. That is why it is a tmpfs: systemd cannot bind a path below
//     an InaccessiblePaths= path.
//   - /run/credentials needs no property. systemd already hides it from every unit with a mount
//     namespace. A unit without credentials cannot access it. A unit with credentials, such as a
//     hook with granted materials, finds only its own there. A property here would replace that and
//     hide a unit's own credentials from it.
//   - At most 256 processes and threads may run. A Go program starts a thread for every four CPUs
//     during garbage collection.
var Hardened = append([]string{
	"--property=NoNewPrivileges=yes",
	"--property=ProtectSystem=strict",
	"--property=ProtectHome=yes",
	"--property=ProtectProc=invisible",
	"--property=ProtectKernelTunables=yes",
	"--property=ProtectKernelModules=yes",
	"--property=ProtectKernelLogs=yes",
	"--property=ProtectControlGroups=yes",
	"--property=ProtectClock=yes",
	"--property=ProtectHostname=yes",
	"--property=RestrictRealtime=yes",
	"--property=LockPersonality=yes",
	"--property=MemoryDenyWriteExecute=yes",
	"--property=SystemCallArchitectures=native",
	"--property=SystemCallFilter=@system-service",
	"--property=SystemCallErrorNumber=EPERM",
	"--property=TemporaryFileSystem=/run/chalkos:ro",
	"--property=TasksMax=256",
}, StoreOnly...)

// UnitTimeout limits each systemctl call about a unit. These calls may happen after the caller's
// context has ended, so they need their own limit.
const UnitTimeout = 10 * time.Second

// systemctl runs systemctl on the manager with args.
func systemctl(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), UnitTimeout)
	defer cancel()
	return Run(ctx, append([]string{"systemctl"}, args...), nil, MaxOutput, Manager)
}

// StopUnit stops and resets a transient unit. This is needed for a unit that may still run after
// systemd-run stopped waiting for it. It is also needed for one that a crashed chalkd left behind,
// because no new unit could start under its name. StopUnit reports no errors.
func StopUnit(unit string) {
	systemctl("stop", unit)
	systemctl("reset-failed", unit)
}

// FailedUnit asks the manager why a transient oneshot unit failed, and then resets the unit. The
// manager keeps the answer until the reset. status is "exit N", "unknown" or the Result. ok is
// false if the manager did not answer.
func FailedUnit(unit string) (result, status string, ok bool) {
	show, err := systemctl("show", "--property=Result", "--property=ExecMainStatus", unit)
	systemctl("reset-failed", unit)
	if err != nil {
		return "", "", false
	}
	props := map[string]string{}
	for _, line := range strings.Split(string(show), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			props[k] = v
		}
	}
	result = props["Result"]
	switch {
	case result != "exit-code" && result != "":
		status = result
	case props["ExecMainStatus"] == "":
		status = "unknown"
	default:
		status = "exit " + props["ExecMainStatus"]
	}
	return result, status, true
}
