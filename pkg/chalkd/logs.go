package chalkd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"time"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/api/node/v1/nodev1connect"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
)

func (s *Server) Logs(ctx context.Context, req *nodev1.LogsRequest, stream nodev1connect.NodeServiceLogsServerStream) error {
	release, err := s.logStreams.take(ctx, logLimits)
	if err != nil {
		return err
	}
	defer release()
	// A stopping chalkd does not wait for a stream that follows the journal.
	if s.Stopping != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(s.Stopping, cancel)()
	}
	if req.CallId != "" && !callIDs.MatchString(req.CallId) {
		return rpc.Errorf(connect.CodeInvalidArgument, "the call ID %q is not 8 to 32 lower-case hex digits", req.CallId)
	}
	journal := s.Journal
	if journal == nil {
		journal = s.journal
	}
	r, err := journal(ctx, req)
	if err != nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		if err := stream.Send(&nodev1.LogsResponse{Line: sc.Text()}); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	return nil
}

// journal runs journalctl for the current boot with the options of a Logs request. Following ends
// when ctx does.
func (s *Server) journal(ctx context.Context, req *nodev1.LogsRequest) (io.ReadCloser, error) {
	cmd := exec.CommandContext(ctx, "journalctl", journalArgs(req, s.started())...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &process{ReadCloser: out, cmd: cmd}, nil
}

type process struct {
	io.ReadCloser
	cmd *exec.Cmd
}

func (p *process) Close() error {
	p.ReadCloser.Close()
	p.cmd.Process.Kill()
	p.cmd.Wait()
	return nil
}

// journalArgs returns journalctl's arguments for a Logs request. For zero lines it passes
// --no-tail, because following otherwise starts at the last ten entries. A call ID, which Logs has
// checked, selects the lines of that call and not of a unit.
func journalArgs(req *nodev1.LogsRequest, started time.Time) []string {
	args := append(thisBoot(started), "--no-pager", "--output=short-iso")
	if req.Lines > 0 {
		args = append(args, "--lines="+strconv.FormatUint(uint64(req.Lines), 10))
	} else if req.Follow {
		args = append(args, "--no-tail")
	}
	switch {
	case req.CallId != "":
		args = append(args, "CHALKOS_CALL_ID="+req.CallId)
	case req.Unit != "":
		args = append(args, "--unit="+req.Unit)
	}
	if req.Follow {
		args = append(args, "--follow")
	}
	return args
}
