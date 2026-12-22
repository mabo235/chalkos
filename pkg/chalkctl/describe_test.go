package chalkctl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/golden"
	"github.com/chalkos-dev/chalkos/pkg/sdk/runsetup"
)

// An out-of-range TCP port reaches the dialer but can never belong to a listener.
// Command tests use this address when only the failure and its source matter.
const unreachableAddress = "127.0.0.1:65536"

// Exercise the status RPC and the same error handling as callNode without
// depending on a particular port being closed or the host permitting sockets.
func TestUnreachableNodeIsOneLine(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 50000}
	node := &target{name: "n1", addr: addr.String(), source: "--address", creds: &credentials{}}
	var output strings.Builder
	for _, cause := range []error{
		os.NewSyscallError("connect", errors.New("connection refused")),
		os.NewSyscallError("socket", errors.New("operation not permitted")),
		os.ErrDeadlineExceeded,
	} {
		nodes := runsetup.Nodes{
			Hints: node.hints(),
			Dial: func(context.Context, string) (*client.Conn, error) {
				return client.InProcessReaching(nil, func() error {
					dial := &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: cause}
					return fmt.Errorf("reach %s (from %s): %w", node.addr, node.source, dial)
				}), nil
			},
		}
		err := nodes.Call(t.Context(), node.name, func(conn *client.Conn) error {
			_, err := (&app{}).readStatus(t.Context(), node, conn)
			return err
		})
		if !errors.Is(err, cause) || !client.NotSent(err) {
			t.Fatalf("expected unsent %v, got %v", cause, err)
		}
		fmt.Fprintln(&output, "chalkctl:", err)
	}
	golden.Check(t, "testdata/unreachable.golden", output.String())
}
