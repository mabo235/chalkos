package lab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/testwait"
)

// testLab writes the state of a lab with two nodes to a new state directory.
func testLab(t *testing.T) (string, *Lab) {
	t.Helper()
	fakeTools(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := StateDir("lab")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	vars := filepath.Join(dir, "OVMF_VARS.fd")
	if err := os.WriteFile(vars, []byte("vars"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := &Lab{Dir: dir, Name: "lab", FirmwareCode: "/fw/CODE.fd", FirmwareVars: vars, Nodes: []Node{
		{Name: "cp1", MAC: "52:54:00:7b:00:11", MemoryMB: 3072, CPUs: 2, ChalkdPort: 15001, Disks: []Disk{{Size: "16G"}}},
		{Name: "w1", MAC: "52:54:00:7b:00:12", MemoryMB: 2048, CPUs: 2, ChalkdPort: 15002, Disks: []Disk{{Size: "16G"}}},
	}}
	if err := l.Write(); err != nil {
		t.Fatal(err)
	}
	if err := l.CheckSockets(); err != nil {
		t.Fatal(err)
	}
	// After the test's supervisors have stopped, stop anything of the lab that is still running,
	// for example because the test failed halfway.
	t.Cleanup(func() {
		// StopLab would send SIGTERM to this process, because the supervisor runs in it.
		if pid, running, _ := Supervisor(dir); running && pid == os.Getpid() {
			t.Error("the test's supervisor runs on")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := StopLab(ctx, dir); err != nil {
			t.Errorf("stop the lab: %v", err)
		}
	})
	return dir, l
}

// syncBuffer is a buffer to which the supervisor can log while the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// supervise runs the lab's supervisor until the test ends or the returned stop is called. The
// supervisor logs to log. supervise returns once the lab is marked as ready.
func supervise(t *testing.T, dir string, log io.Writer) (stop func() error) {
	t.Helper()
	return runUntilReady(t, func(ctx context.Context) error { return Supervise(ctx, dir, log) }, func() bool { return Ready(dir) })
}

// runUntilReady runs run until the test ends or the returned stop is called. It returns once ready
// returns true. If run ends before that, the test fails with run's error.
func runUntilReady(t testing.TB, run func(context.Context) error, ready func() bool) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	// The result of run is stored once before done is closed, so both the ready check and stop can
	// read it.
	var result error
	done := make(chan struct{})
	go func() {
		result = run(ctx)
		close(done)
	}()
	stop = func() error {
		cancel()
		<-done
		return result
	}
	t.Cleanup(func() { stop() })
	testwait.Eventually(t, "the lab to get ready", func() bool {
		select {
		case <-done:
			t.Fatalf("the supervisor ended before the lab was ready: %v", result)
		default:
		}
		return ready()
	})
	return stop
}

// fatalTB records the first fatal failure and the cleanups of a helper under test.
type fatalTB struct {
	testing.TB
	fatal    string
	cleanups []func()
}

func (f *fatalTB) Helper() {}

func (f *fatalTB) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }

func (f *fatalTB) Fatalf(format string, args ...any) {
	f.fatal = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// TestRunUntilReadyReportsAStartupFailure checks that the test fails with the supervisor's own
// error if the supervisor ends before the lab is ready. The cleanup must then return and not wait
// for a second result.
func TestRunUntilReadyReportsAStartupFailure(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		tb := &fatalTB{TB: t}
		helped := make(chan struct{})
		go func() {
			defer close(helped)
			runUntilReady(tb, func(context.Context) error { return errors.New("no switch") }, func() bool { return false })
		}()
		<-helped
		if !strings.Contains(tb.fatal, "no switch") {
			t.Errorf("the failure = %q; want the supervisor's error", tb.fatal)
		}
		// If a cleanup waits forever, the bubble deadlocks and the test fails.
		for _, fn := range slices.Backward(tb.cleanups) {
			fn()
		}
	})
}

// TestSupervisorRunsTheLab checks that the supervisor:
//
//   - starts the switch and the lab's VMs with their TPMs, and records its PID;
//   - refuses a second supervisor;
//   - lets others attach to the VMs, detach and attach again;
//   - stops everything when it ends.
func TestSupervisorRunsTheLab(t *testing.T) {
	dir, l := testLab(t)
	stop := supervise(t, dir, io.Discard)

	if pid, running, err := Supervisor(dir); err != nil || !running || pid != os.Getpid() {
		t.Errorf("Supervisor = %d, %v, %v; want this process", pid, running, err)
	}
	if err := Supervise(context.Background(), dir, io.Discard); err == nil || !strings.Contains(err.Error(), "a supervisor runs the lab") {
		t.Errorf("a second supervisor = %v", err)
	}
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		if !Running(c) {
			t.Errorf("%s does not run", n.Name)
		}
		vars, err := os.ReadFile(filepath.Join(c.Dir, "OVMF_VARS.fd"))
		if err != nil || string(vars) != "vars" {
			t.Errorf("%s's firmware variables = %q, %v; want the lab's", n.Name, vars, err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cp1 := l.VMConfig(l.Nodes[0])
	for attach := range 2 {
		vm, err := AttachVM(ctx, cp1)
		if err != nil {
			t.Fatalf("attach %d: %v", attach, err)
		}
		m, err := vm.Console.WaitFor(ctx, regexp.MustCompile(`certificate fingerprint ([0-9a-f]{64})`))
		if err != nil || m[1] != fakeFingerprint {
			t.Errorf("attach %d: the console = %v, %v; want the fingerprint", attach, m, err)
		}
		if err := vm.SetLink(false); err != nil {
			t.Errorf("attach %d: QMP: %v", attach, err)
		}
		// QEMU serves one QMP client at a time.
		busy, cancelBusy := context.WithTimeout(ctx, 200*time.Millisecond)
		if _, err := AttachVM(busy, cp1); err == nil || !strings.Contains(err.Error(), "another client may hold the QMP socket") {
			t.Errorf("attach %d: a second client = %v", attach, err)
		}
		cancelBusy()
		vm.Detach()
		if !Running(cp1) {
			t.Fatalf("attach %d: detaching stopped the VM", attach)
		}
	}

	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if _, running, _ := Supervisor(dir); running {
		t.Error("the supervisor still runs")
	}
	if Ready(dir) {
		t.Error("the lab is ready without a supervisor")
	}
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		if Running(c) {
			t.Errorf("%s runs on", n.Name)
		}
		if _, ok := runningPID(filepath.Join(c.tpmDir(), "swtpm.pid"), c.tpmDir()); ok {
			t.Errorf("the TPM of %s runs on", n.Name)
		}
	}
	if _, ok := runningPID(filepath.Join(dir, "switch.pid"), filepath.Join(dir, "switch")); ok {
		t.Error("the switch runs on")
	}
	if _, err := AttachVM(ctx, cp1); err == nil || !strings.Contains(err.Error(), "does not run") {
		t.Errorf("attach to a stopped VM = %v", err)
	}
}

// TestStopLabWithoutSupervisor checks that VMs, TPMs and a switch are stopped if they are still
// running without the supervisor that started them, for example after it was killed.
func TestStopLabWithoutSupervisor(t *testing.T) {
	dir, l := testLab(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sw, err := StartSwitch(ctx, filepath.Join(dir, "switch"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sw.Stop)
	for _, n := range l.Nodes {
		vm, err := StartVM(ctx, l.VMConfig(n))
		if err != nil {
			t.Fatal(err)
		}
		vm.Detach()
	}
	if err := StopLab(ctx, dir); err != nil {
		t.Fatal(err)
	}
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		if Running(c) {
			t.Errorf("%s runs on", n.Name)
		}
		if _, ok := runningPID(filepath.Join(c.tpmDir(), "swtpm.pid"), c.tpmDir()); ok {
			t.Errorf("the TPM of %s runs on", n.Name)
		}
	}
	if _, ok := runningPID(filepath.Join(dir, "switch.pid"), filepath.Join(dir, "switch")); ok {
		t.Error("the switch runs on")
	}
}

// TestStopLabStopsTheSupervisor checks that StopLab makes a running supervisor stop the lab.
func TestStopLabStopsTheSupervisor(t *testing.T) {
	dir, l := testLab(t)
	stop := supervise(t, dir, io.Discard)
	// The supervisor runs in this process, which handles the SIGTERM from StopLab like chalklab.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	defer signal.Stop(sig)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-sig
		stop()
	}()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	if err := StopLab(stopCtx, dir); err != nil {
		t.Fatal(err)
	}
	<-stopped
	if Running(l.VMConfig(l.Nodes[1])) {
		t.Error("w1 runs on")
	}
}

// TestStateDir checks that labs are in $XDG_STATE_HOME/chalklab, or in ~/.local/state/chalklab.
func TestStateDir(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/state")
	if dir, err := StateDir("lab"); err != nil || dir != "/state/chalklab/lab" {
		t.Errorf("StateDir = %q, %v", dir, err)
	}
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "/home/alice")
	if dir, err := StateDir("lab"); err != nil || dir != "/home/alice/.local/state/chalklab/lab" {
		t.Errorf("StateDir without XDG_STATE_HOME = %q, %v", dir, err)
	}
	t.Setenv("XDG_STATE_HOME", "state")
	if _, err := StateDir("lab"); err == nil {
		t.Error("took a relative XDG_STATE_HOME")
	}
	t.Setenv("XDG_STATE_HOME", "/state")
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	if err := os.MkdirAll(filepath.Join(root, "chalklab"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "chalklab", "linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := StateDir("linked"); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("StateDir of a symlink = %v", err)
	}
	for _, name := range []string{"", ".", "..", "../../..", "a/b", "/etc", "Lab", "-lab", "lab-"} {
		if dir, err := StateDir(name); err == nil || !strings.Contains(err.Error(), "is not a lab's name") {
			t.Errorf("StateDir(%q) = %q, %v", name, dir, err)
		}
	}
	l := &Lab{Dir: "/" + strings.Repeat("d", 100), Nodes: []Node{{Name: "cp1"}}}
	if err := l.CheckSockets(); err == nil || !strings.Contains(err.Error(), "XDG_STATE_HOME") {
		t.Errorf("CheckSockets of a long directory = %v", err)
	}
}

// TestLabVMConfig checks that a VM's configuration forwards chalkd's port and has the lab's disk,
// switch, TPM and guest agent.
func TestLabVMConfig(t *testing.T) {
	l := &Lab{Dir: "/lab", FirmwareCode: "/fw/CODE.fd", FirmwareVars: "/lab/OVMF_VARS.fd", GuestForwards: []GuestForward{{Guest: "10.0.2.100:5000", Host: "127.0.0.1:5000"}}}
	c := l.VMConfig(Node{Name: "cp1", MAC: "52:54:00:7b:00:11", MemoryMB: 3072, CPUs: 2, ChalkdPort: 15001, Disks: []Disk{{Size: "16G"}, {Size: "1G", Serial: "chalk-data"}}})
	data, _ := json.Marshal(c)
	want := VMConfig{Name: "cp1", Dir: "/lab/cp1", FirmwareCode: "/fw/CODE.fd", FirmwareVars: "/lab/OVMF_VARS.fd",
		Disks: []VMDisk{{Path: "/lab/cp1/disk.qcow2"}, {Path: "/lab/cp1/disk1.qcow2", Serial: "chalk-data"}}, MemoryMB: 3072, CPUs: 2, TPM: true,
		Forwards: []Forward{{Host: 15001, Guest: 50000}}, GuestForwards: l.GuestForwards,
		Switch: "/lab/switch", MAC: "52:54:00:7b:00:11", GuestAgent: true}
	wantData, _ := json.Marshal(want)
	if string(data) != string(wantData) {
		t.Errorf("VMConfig = %s, want %s", data, wantData)
	}
}

// TestPingGuestAgent checks that answers to earlier requests are skipped until the answer to
// guest-sync arrives, and that the ping is sent after that.
func TestPingGuestAgent(t *testing.T) {
	dir, err := os.MkdirTemp("", "qga")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	vm := &VM{Config: VMConfig{Dir: dir}}
	l, err := net.Listen("unix", vm.Config.GuestAgentSocket())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var mu sync.Mutex
	var commands []string
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		dec := json.NewDecoder(conn)
		for {
			var req struct {
				Execute   string
				Arguments struct{ ID int64 }
			}
			if dec.Decode(&req) != nil {
				return
			}
			mu.Lock()
			commands = append(commands, req.Execute)
			mu.Unlock()
			switch req.Execute {
			case "guest-sync":
				fmt.Fprintf(conn, "{\"return\": 12}\n{\"return\": %d}\n", req.Arguments.ID)
			case "guest-ping":
				fmt.Fprintln(conn, `{"return": {}}`)
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := vm.PingGuestAgent(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(commands, " ") != "guest-sync guest-ping" {
		t.Errorf("commands %q", commands)
	}
}

// TestVMExitKeepsTheLab checks that the lab's other VMs keep running when one exits, for example
// because its guest powered off. When asked, the supervisor starts the VM again with its ports.
func TestVMExitKeepsTheLab(t *testing.T) {
	dir, l := testLab(t)
	var log syncBuffer
	supervise(t, dir, &log)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cp1, w1 := l.VMConfig(l.Nodes[0]), l.VMConfig(l.Nodes[1])
	cp1PID, _ := runningPID(cp1.pidPath(), cp1.Dir)
	pid, ok := runningPID(w1.pidPath(), w1.Dir)
	if !ok {
		t.Fatal("w1 does not run")
	}
	syscall.Kill(pid, syscall.SIGTERM)
	testwait.Eventually(t, "the lab to be not ready after w1 exited", func() bool { return !Ready(dir) && !Running(w1) })
	if _, running, err := Supervisor(dir); err != nil || !running {
		t.Fatalf("the supervisor ended after w1 exited: %v", err)
	}
	if pid, ok := runningPID(cp1.pidPath(), cp1.Dir); !ok || pid != cp1PID {
		t.Error("cp1 does not run on after w1 exited")
	}
	if !strings.Contains(log.String(), "the VM of w1 exited") {
		t.Errorf("the supervisor logged %q, want w1's exit", log.String())
	}
	if _, ok := runningPID(filepath.Join(w1.tpmDir(), "swtpm.pid"), w1.tpmDir()); ok {
		t.Error("the TPM of w1 runs on after its VM exited")
	}

	if err := StartStopped(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if !Ready(dir) {
		t.Error("the lab is not ready once w1 started again")
	}
	pid, ok = runningPID(w1.pidPath(), w1.Dir)
	if !ok {
		t.Fatal("w1 does not run after the start")
	}
	cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if want := fmt.Sprintf("hostfwd=tcp:127.0.0.1:%d-:50000", l.Nodes[1].ChalkdPort); !strings.Contains(string(cmdline), want) {
		t.Errorf("w1 runs without its port: %q", cmdline)
	}
	if pid, ok := runningPID(cp1.pidPath(), cp1.Dir); !ok || pid != cp1PID {
		t.Error("the start restarted cp1, which ran")
	}
	// If all VMs of the lab are running, there is nothing to start.
	if err := StartStopped(ctx, dir); err != nil {
		t.Errorf("StartStopped of a running lab = %v", err)
	}
}

// TestStartWhileAVMExits checks that a VM is started if its QEMU has removed its PID file but not
// exited yet. The supervisor still counts this VM as running when it gets the first start request.
func TestStartWhileAVMExits(t *testing.T) {
	dir, l := testLab(t)
	t.Setenv(fakeQEMULinger, "w1")
	supervise(t, dir, io.Discard)
	// After it is started again, w1 exits on SIGTERM.
	os.Unsetenv(fakeQEMULinger)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The supervisor runs in this process, so the test also gets each start signal from
	// StartStopped.
	asked := make(chan os.Signal, 10)
	signal.Notify(asked, startSignal)
	defer signal.Stop(asked)

	w1 := l.VMConfig(l.Nodes[1])
	pid, ok := runningPID(w1.pidPath(), w1.Dir)
	if !ok {
		t.Fatal("w1 does not run")
	}
	syscall.Kill(pid, syscall.SIGTERM)
	testwait.Eventually(t, "w1's QEMU to remove its PID file", func() bool { return !Running(w1) })
	started := make(chan error, 1)
	go func() { started <- StartStopped(ctx, dir) }()
	// The supervisor skips w1 while its QEMU is running, so StartStopped asks again until w1 is
	// started.
	for range 2 {
		select {
		case <-asked:
		case err := <-started:
			t.Fatalf("StartStopped ended while w1's QEMU runs: %v", err)
		}
	}
	syscall.Kill(pid, syscall.SIGKILL)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if newPID, ok := runningPID(w1.pidPath(), w1.Dir); !ok || newPID == pid {
		t.Error("w1 was not started again")
	}
}

// TestStartAgain checks that a lab with a supervisor is not started again. A lab without one is
// started again from its state, even if a reboot of the host left stale sockets.
func TestStartAgain(t *testing.T) {
	dir, l := testLab(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stop := supervise(t, dir, io.Discard)
	if err := PrepareStart(ctx, dir); err == nil || !strings.Contains(err.Error(), "runs the lab") {
		t.Errorf("PrepareStart of a supervised lab = %v, want a refusal", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := StartStopped(ctx, dir); err == nil || !strings.Contains(err.Error(), "no supervisor") {
		t.Errorf("StartStopped without a supervisor = %v", err)
	}

	// A reboot of the host leaves the switch's socket behind.
	os.Remove(filepath.Join(dir, "switch", "ctl"))
	if err := os.MkdirAll(filepath.Join(dir, "switch"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "switch", "ctl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareStart(ctx, dir); err != nil {
		t.Fatal(err)
	}
	supervise(t, dir, io.Discard)
	for _, n := range l.Nodes {
		c := l.VMConfig(n)
		pid, ok := runningPID(c.pidPath(), c.Dir)
		if !ok {
			t.Fatalf("%s does not run after the start", n.Name)
		}
		cmdline, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if want := fmt.Sprintf("hostfwd=tcp:127.0.0.1:%d-:50000", n.ChalkdPort); !strings.Contains(string(cmdline), want) {
			t.Errorf("%s runs without its port: %q", n.Name, cmdline)
		}
	}
}

// TestStartSwitchOverAStaleSocket checks that StartSwitch waits for the new switch and is not
// misled by a socket that an earlier switch left behind.
func TestStartSwitchOverAStaleSocket(t *testing.T) {
	fakeTools(t)
	dir := filepath.Join(t.TempDir(), "switch")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ctl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := StartSwitch(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	conn, err := net.Dial("unix", filepath.Join(dir, "ctl"))
	if err != nil {
		t.Fatalf("the switch does not listen once started: %v", err)
	}
	conn.Close()
}

// TestSupervisorPIDNotYetWritten checks that Supervisor waits for the PID if a supervisor has the
// lock but has not written its PID yet, and gives up if the PID is never written.
func TestSupervisorPIDNotYetWritten(t *testing.T) {
	testwait.Bubble(t, func(t *testing.T) {
		dir := t.TempDir()
		lock, err := os.OpenFile(filepath.Join(dir, supervisorFile), os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Supervisor(dir); err == nil || !strings.Contains(err.Error(), "holds no PID") {
			t.Errorf("Supervisor without a PID = %v", err)
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			lock.WriteString("4242\n")
		}()
		if pid, running, err := Supervisor(dir); err != nil || !running || pid != 4242 {
			t.Errorf("Supervisor = %d, %v, %v; want 4242 once written", pid, running, err)
		}
	})
}

// TestRunningPIDMatchesTheDirectory checks that a process only counts as one of the lab's if its
// command line has the lab's directory. A directory whose name only starts the same does not count.
func TestRunningPIDMatchesTheDirectory(t *testing.T) {
	fakeTools(t)
	base := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	other := filepath.Join(base, "lab2", "switch")
	s, err := StartSwitch(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if _, ok := runningPID(other+".pid", other); !ok {
		t.Error("the switch is not taken for its own directory's")
	}
	if _, ok := runningPID(other+".pid", filepath.Join(base, "lab")); ok {
		t.Error("the switch of lab2 is taken for one of lab")
	}
	if _, ok := runningPID(other+".pid", filepath.Join(base, "lab2")); !ok {
		t.Error("the switch of lab2 is not taken for one of lab2")
	}
}

// fakeGuestAgent answers guest-sync like the real agent and sends each command it gets to the
// returned channel. It answers guest-shutdown with the error shutdownError. If that is empty, it
// closes the connection without an answer, as when the guest shuts down.
func fakeGuestAgent(t *testing.T, vm *VM, shutdownError string) <-chan string {
	t.Helper()
	l, err := net.Listen("unix", vm.Config.GuestAgentSocket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	commands := make(chan string, 10)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		dec := json.NewDecoder(conn)
		for {
			var req struct {
				Execute   string
				Arguments struct{ ID int64 }
			}
			if dec.Decode(&req) != nil {
				return
			}
			commands <- req.Execute
			switch {
			case req.Execute == "guest-sync":
				fmt.Fprintf(conn, "{\"return\": %d}\n", req.Arguments.ID)
			case req.Execute == "guest-shutdown" && shutdownError != "":
				fmt.Fprintf(conn, "{\"error\": {\"class\": \"GenericError\", \"desc\": %q}}\n", shutdownError)
			case req.Execute == "guest-shutdown":
				return
			}
		}
	}()
	return commands
}

// TestShutdownGuest asks the guest agent to shut the guest down. The agent only answers if it
// cannot.
func TestShutdownGuest(t *testing.T) {
	for _, failure := range []string{"", "Failed to execute child process “/sbin/poweroff”"} {
		dir, err := os.MkdirTemp("", "qga")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		vm := &VM{Config: VMConfig{Dir: dir}}
		commands := fakeGuestAgent(t, vm, failure)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = vm.ShutdownGuest(ctx)
		if failure == "" && err != nil || failure != "" && (err == nil || !strings.Contains(err.Error(), failure)) {
			t.Errorf("ShutdownGuest with the agent answering %q = %v", failure, err)
		}
		if got := []string{<-commands, <-commands}; strings.Join(got, " ") != "guest-sync guest-shutdown" {
			t.Errorf("commands %q", got)
		}
	}
}

// TestStartErrorLoggedOnce checks that a VM's start that keeps failing with the same error is only
// logged once, however often it is requested. After a successful start, the next failure is logged
// again.
func TestStartErrorLoggedOnce(t *testing.T) {
	dir, l := testLab(t)
	t.Setenv(fakeQEMUFail, "")
	var log syncBuffer
	supervise(t, dir, &log)
	w1 := l.VMConfig(l.Nodes[1])
	stopW1 := func() {
		t.Helper()
		pid, ok := runningPID(w1.pidPath(), w1.Dir)
		if !ok {
			t.Fatal("w1 does not run")
		}
		syscall.Kill(pid, syscall.SIGTERM)
		testwait.Eventually(t, "w1 to stop", func() bool { return !Ready(dir) && !Running(w1) })
	}
	// failingStarts makes the QEMU of w1 fail, lets StartStopped ask for three starts, and waits
	// until the supervisor has logged a total of logs failed starts.
	failingStarts := func(logs int) {
		t.Helper()
		// The supervisor runs in this process, so the test also gets each start signal from
		// StartStopped.
		asked := make(chan os.Signal, 10)
		signal.Notify(asked, startSignal)
		defer signal.Stop(asked)
		os.Setenv(fakeQEMUFail, "no firmware")
		defer os.Unsetenv(fakeQEMUFail)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- StartStopped(ctx, dir) }()
		for range 3 {
			select {
			case <-asked:
			case err := <-done:
				t.Fatalf("StartStopped with a failing QEMU = %v", err)
			}
		}
		cancel()
		<-done
		testwait.Eventually(t, "the failed start to be logged", func() bool {
			return strings.Count(log.String(), "start the VM of w1") >= logs
		})
	}
	stopW1()
	failingStarts(1)
	if got := strings.Count(log.String(), "start the VM of w1"); got != 1 {
		t.Errorf("logged the failed start %d times, want once:\n%s", got, log.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := StartStopped(ctx, dir); err != nil {
		t.Fatal(err)
	}
	stopW1()
	failingStarts(2)
	if got := strings.Count(log.String(), "start the VM of w1"); got != 2 {
		t.Errorf("logged the failed start %d times, want once after each start that worked:\n%s", got, log.String())
	}
	if err := StartStopped(ctx, dir); err != nil {
		t.Fatal(err)
	}
}
