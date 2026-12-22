package lab

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/poll"
)

// daemon is a helper process started by this process, such as swtpm or the switch.
type daemon struct {
	cmd      *exec.Cmd
	exited   chan struct{}
	stopOnce sync.Once
}

// startDaemon starts cmd and waits until it creates the file ready. If the process exits first,
// hint is added to the error, for example to say where its log is.
func startDaemon(ctx context.Context, cmd *exec.Cmd, ready, hint string) (*daemon, error) {
	name := cmd.Args[0]
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	d := &daemon{cmd: cmd, exited: make(chan struct{})}
	go func() {
		cmd.Wait()
		close(d.exited)
	}()
	err := poll.UntilDone(ctx, fmt.Sprintf("%s to create %s", name, ready), 20*time.Millisecond, func(context.Context) error {
		_, err := os.Stat(ready)
		if err == nil {
			return nil
		}
		select {
		case <-d.exited:
			return poll.Permanent{Err: fmt.Errorf("%s exited before creating %s%s", name, ready, hint)}
		default:
			return err
		}
	})
	if err != nil {
		d.Stop()
		return nil, err
	}
	return d, nil
}

// Stop kills the process and waits for it to exit.
func (d *daemon) Stop() {
	d.stopOnce.Do(func() {
		d.cmd.Process.Kill()
		<-d.exited
	})
}

// stopDaemonIn kills a process that another process started. Its PID is in pidFile, and its command
// line must contain dir.
func stopDaemonIn(pidFile, dir string) {
	if pid, ok := runningPID(pidFile, dir); ok {
		syscall.Kill(pid, syscall.SIGKILL)
		stopProcess(pid, dir, 10*time.Second)
	}
}
