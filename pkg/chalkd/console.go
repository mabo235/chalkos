package chalkd

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
)

// ConsoleSocket is the console's socket in chalkd's run directory.
const ConsoleSocket = "console.sock"

// ListenConsole listens on the console's socket in dir, chalkd's run directory. It creates the
// directory if needed, and gives only root access to the directory and the socket. It replaces a
// socket left behind by an earlier chalkd.
func ListenConsole(dir string) (net.Listener, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	// chalkd runs as root and makes root the owner. Tests do not run as root and keep their own
	// user.
	if os.Geteuid() == 0 {
		if err := os.Lchown(dir, 0, 0); err != nil {
			return nil, err
		}
	}
	path := filepath.Join(dir, ConsoleSocket)
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}
