package lab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

// swtpm is a software TPM 2.0 emulator. Its state is in a directory, so it survives restarts.
type swtpm struct {
	*daemon
	// socket is the control socket to which QEMU's tpm-emulator backend connects.
	socket string
}

// startSWTPM starts swtpm with its state in stateDir and waits for the control socket.
func startSWTPM(ctx context.Context, stateDir string) (*swtpm, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	sock := filepath.Join(stateDir, "swtpm.sock")
	logPath := filepath.Join(stateDir, "swtpm.log")
	os.Remove(sock)

	cmd := exec.Command("swtpm", "socket", "--tpm2",
		"--tpmstate", "dir="+stateDir,
		"--ctrl", "type=unixio,path="+sock,
		"--pid", "file="+filepath.Join(stateDir, "swtpm.pid"),
		"--log", "file="+logPath+",level=5")
	d, err := startDaemon(ctx, cmd, sock, "; see "+logPath)
	if err != nil {
		return nil, err
	}
	return &swtpm{daemon: d, socket: sock}, nil
}

// stopSWTPMIn kills the swtpm with its state in stateDir that another process started. It keeps the
// state directory.
func stopSWTPMIn(stateDir string) {
	stopDaemonIn(filepath.Join(stateDir, "swtpm.pid"), stateDir)
}
