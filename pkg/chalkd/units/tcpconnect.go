package units

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/cli"
)

// dialer opens a connection, like net.Dialer.DialContext. Tests replace it.
type dialer func(ctx context.Context, network, address string) (net.Conn, error)

// dial opens real connections.
var dial dialer = (&net.Dialer{}).DialContext

// timeoutStatus is tcp-connect's exit status after a timeout. It is the same as that of coreutils'
// timeout.
const timeoutStatus = 124

// TCPConnect opens a TCP connection to address and port with dial, closes it again, and prints
// "connected to <address> port <port>" to stdout. If it fails, it prints the reason to stderr. The
// exit status is 124 after a timeout and 1 for any other error, such as a refused connection.
func TCPConnect(ctx context.Context, dial dialer, address, port string, timeout time.Duration, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := dial(ctx, "tcp", net.JoinHostPort(address, port))
	if err == nil {
		_ = conn.Close()
		fmt.Fprintf(stdout, "connected to %s port %s\n", address, port)
		return nil
	}
	if ctx.Err() != nil {
		fmt.Fprintf(stderr, "no connection to %s port %s within %d seconds\n", address, port, int(timeout/time.Second))
		return cli.Status(timeoutStatus)
	}
	// Print only the system call's error, such as "connection refused". The full error would repeat
	// the address and port.
	if se, ok := errors.AsType[*os.SyscallError](err); ok {
		err = se.Err
	}
	fmt.Fprintf(stderr, "no connection to %s port %s: %v\n", address, port, err)
	return cli.Status(1)
}
