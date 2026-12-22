package lab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/poll"
)

const (
	// supervisorFile has the PID of the lab's supervisor, which locks the file while it runs.
	supervisorFile = "supervisor.pid"
	// readyFile exists while every VM of the lab is running.
	readyFile = "supervisor.ready"
)

// startSignal asks a supervisor to start the VMs of its lab that are not running.
const startSignal = syscall.SIGUSR1

// Supervise runs the lab in dir until ctx ends. It starts the switch and then each node's VM with
// its TPM, and marks the lab as ready once all are running. It stops them when it ends or if a
// start fails. If a VM exits, this is logged to log and the others keep running, but the lab is not
// ready until StartStopped restarts the VM. Supervise has the lab's lock while it runs, so a lab
// only has one supervisor.
func Supervise(ctx context.Context, dir string, log io.Writer) error {
	// This must happen before the PID is written, because a process that reads the PID may send the
	// signal at once.
	start := make(chan os.Signal, 1)
	signal.Notify(start, startSignal)
	defer signal.Stop(start)

	s := &supervisor{dir: dir, log: log, vms: map[string]*VM{}, exited: make(chan *VM), failed: map[string]string{}}
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	os.Remove(s.readyPath())
	defer os.Remove(s.readyPath())

	if s.lab, err = ReadLab(dir); err != nil {
		return err
	}
	sw, err := StartSwitch(ctx, filepath.Join(dir, "switch"))
	if err != nil {
		return err
	}
	defer sw.Stop()
	defer s.stopVMs()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return s.run(ctx, start)
}

// supervisor keeps the VMs of a lab running.
type supervisor struct {
	dir string
	lab *Lab
	log io.Writer
	// vms are the running VMs by node.
	vms map[string]*VM
	// exited receives each VM that exits.
	exited chan *VM
	// failed has the error of each VM's last start by node. A successful start removes it.
	failed map[string]string
}

func (s *supervisor) readyPath() string { return filepath.Join(s.dir, readyFile) }

// lock takes the lab's lock and writes this process's PID to the file. The lock is released when
// the returned file is closed.
func (s *supervisor) lock() (*os.File, error) {
	lock, err := atomicfile.Lock(filepath.Join(s.dir, supervisorFile), 0o600, false)
	if errors.Is(err, atomicfile.ErrLocked) {
		return nil, fmt.Errorf("a supervisor runs the lab in %s already", s.dir)
	}
	if err != nil {
		return nil, err
	}
	if err := lock.Truncate(0); err != nil {
		lock.Close()
		return nil, err
	}
	if _, err := lock.WriteString(strconv.Itoa(os.Getpid()) + "\n"); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// run starts every VM and marks the lab as ready. Until ctx ends, it then cleans up after VMs that
// exit, and starts stopped VMs when asked to.
func (s *supervisor) run(ctx context.Context, start <-chan os.Signal) error {
	for _, n := range s.lab.Nodes {
		if err := s.startVM(ctx, n); err != nil {
			return err
		}
	}
	if err := os.WriteFile(s.readyPath(), nil, 0o600); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case vm := <-s.exited:
			s.reap(vm)
		case <-start:
			if err := s.restartStopped(ctx); err != nil {
				return err
			}
		}
	}
}

// startVM starts a node's VM and watches until it exits or ctx ends.
func (s *supervisor) startVM(ctx context.Context, n Node) error {
	vm, err := StartVM(ctx, s.lab.VMConfig(n))
	if err != nil {
		return fmt.Errorf("start the VM of %s: %w", n.Name, err)
	}
	// The supervisor only keeps the VM running and stops it with SIGTERM. Other processes read its
	// console and connect to its QMP socket, which serves one client at a time.
	vm.follower.Close()
	vm.QMP.Close()
	vm.QMP = nil
	s.vms[n.Name] = vm
	go func() {
		select {
		case <-vm.exited:
			select {
			case s.exited <- vm:
			case <-ctx.Done():
			}
		case <-ctx.Done():
		}
	}()
	return nil
}

// reap cleans up after a VM that exited. It stops the VM's TPM and marks the lab as not ready.
func (s *supervisor) reap(vm *VM) {
	if s.vms[vm.Config.Name] != vm {
		return
	}
	vm.Stop()
	delete(s.vms, vm.Config.Name)
	// Log this first, so that the reason is already in the log when someone sees that the lab is
	// not ready.
	fmt.Fprintf(s.log, "%s the VM of %s exited; chalklab start starts it again\n", time.Now().Format(time.RFC3339), vm.Config.Name)
	os.Remove(s.readyPath())
}

// restartStopped starts the VMs that are not running and marks the lab as ready once all are.
func (s *supervisor) restartStopped(ctx context.Context) error {
	// A VM may have exited without this process knowing yet.
	for _, vm := range s.vms {
		select {
		case <-vm.exited:
			s.reap(vm)
		default:
		}
	}
	for _, n := range s.lab.Nodes {
		if s.vms[n.Name] != nil {
			continue
		}
		if err := s.startVM(ctx, n); err != nil {
			// StartStopped asks every second while it waits. Log a VM that keeps failing with the
			// same error only once.
			if s.failed[n.Name] != err.Error() {
				fmt.Fprintf(s.log, "%s %v\n", time.Now().Format(time.RFC3339), err)
				s.failed[n.Name] = err.Error()
			}
			continue
		}
		delete(s.failed, n.Name)
		fmt.Fprintf(s.log, "%s started the VM of %s again\n", time.Now().Format(time.RFC3339), n.Name)
	}
	if len(s.vms) == len(s.lab.Nodes) {
		return os.WriteFile(s.readyPath(), nil, 0o600)
	}
	return nil
}

// stopVMs stops the running VMs.
func (s *supervisor) stopVMs() {
	var wg sync.WaitGroup
	for _, vm := range s.vms {
		wg.Go(func() { vm.Stop() })
	}
	wg.Wait()
}

// StartStopped asks the supervisor of the lab in dir to start the VMs that are not running, and
// waits until all are. It fails if the lab has no supervisor or if the supervisor ends.
func StartStopped(ctx context.Context, dir string) error {
	l, err := ReadLab(dir)
	if err != nil {
		return err
	}
	pid, running, err := Supervisor(dir)
	if err != nil {
		return err
	}
	if !running {
		return fmt.Errorf("no supervisor runs the lab in %s", dir)
	}
	// QEMU removes its PID file shortly before it exits. In that time the VM looks stopped here,
	// but the supervisor still counts it as running and skips it. So ask again until every VM is
	// running. The supervisor only starts VMs that are not running, so this never starts one twice.
	var signalled time.Time
	err = poll.UntilDone(ctx, "", 100*time.Millisecond, func(context.Context) error {
		if _, running, err := Supervisor(dir); err != nil {
			return poll.Permanent{Err: err}
		} else if !running {
			return poll.Permanent{Err: fmt.Errorf("the supervisor %d ended; see %s", pid, filepath.Join(dir, "supervisor.log"))}
		}
		// The lab may still be marked as ready if the supervisor does not know yet that a VM
		// exited.
		if Ready(dir) && allRunning(l) {
			return nil
		}
		if time.Since(signalled) >= time.Second {
			if err := syscall.Kill(pid, startSignal); err != nil {
				return poll.Permanent{Err: fmt.Errorf("signal the supervisor %d: %w", pid, err)}
			}
			signalled = time.Now()
		}
		return errors.New("a VM does not run yet")
	})
	if err != nil && ctx.Err() != nil {
		return fmt.Errorf("waiting for the supervisor %d to start the VMs: %w; see %s", pid, ctx.Err(), filepath.Join(dir, "supervisor.log"))
	}
	return err
}

func allRunning(l *Lab) bool { return len(l.Stopped()) == 0 }

// Ready reports whether the lab has a supervisor and all its VMs are running.
func Ready(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, readyFile))
	return err == nil
}

// Supervisor returns the PID of the supervisor of the lab in dir, and whether there is one.
func Supervisor(dir string) (int, bool, error) {
	f, err := os.Open(filepath.Join(dir, supervisorFile))
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); {
	case err == nil:
		return 0, false, nil
	case !errors.Is(err, syscall.EWOULDBLOCK):
		return 0, false, err
	}
	// A supervisor writes its PID right after it has taken the lock.
	var pid int
	err = poll.Until(context.Background(), "", 5*time.Second, 20*time.Millisecond, func(context.Context) error {
		data, err := os.ReadFile(f.Name())
		if err != nil {
			return poll.Permanent{Err: err}
		}
		s := strings.TrimSpace(string(data))
		if s == "" {
			return fmt.Errorf("%s holds no PID", f.Name())
		}
		if pid, err = strconv.Atoi(s); err != nil {
			return poll.Permanent{Err: fmt.Errorf("%s holds no PID: %w", f.Name(), err)}
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return pid, true, nil
}

// PrepareStart prepares a lab without a supervisor to start again from its state, for example after
// the host was rebooted or the supervisor was killed. It stops everything of the lab that is still
// running. It refuses a lab that has a supervisor. For such a lab, StartStopped starts the stopped
// VMs.
func PrepareStart(ctx context.Context, dir string) error {
	if pid, running, err := Supervisor(dir); err != nil {
		return err
	} else if running {
		return fmt.Errorf("the supervisor %d runs the lab in %s", pid, dir)
	}
	return StopLab(ctx, dir)
}

// StopLab stops the lab in dir. The supervisor stops the VMs and the switch. Anything that runs
// without a supervisor, for example after it was killed, is stopped too. StopLab fails if something
// of the lab is still running afterwards.
func StopLab(ctx context.Context, dir string) error {
	pid, running, err := Supervisor(dir)
	if err != nil {
		return err
	}
	if running {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("stop the supervisor: %w", err)
		}
		err := poll.UntilDone(ctx, fmt.Sprintf("the supervisor %d to stop the lab", pid), 100*time.Millisecond, func(context.Context) error {
			_, running, err := Supervisor(dir)
			switch {
			case err != nil:
				return poll.Permanent{Err: err}
			case running:
				return errors.New("it runs")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	l, err := ReadLab(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var left []string
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		if pid, ok := runningPID(c.pidPath(), c.Dir); ok {
			syscall.Kill(pid, syscall.SIGTERM)
			stopProcess(pid, c.Dir, 10*time.Second)
		}
		stopSWTPMIn(c.tpmDir())
		if Running(c) {
			left = append(left, n.Name)
		}
	}
	// A switch that another process started. Its sockets are in dir/switch.
	sw := filepath.Join(dir, "switch")
	stopDaemonIn(sw+".pid", sw)
	if len(left) > 0 {
		return fmt.Errorf("the VMs of %s still run", strings.Join(left, ", "))
	}
	return nil
}
