package lab

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// DenyIOURing makes io_uring unavailable to this process and to programs that it starts later, such
// as QEMU. QEMU's main loop with io_uring loses commands to the TPM emulator
// (https://gitlab.com/qemu-project/qemu/-/issues/4581). Without io_uring it uses epoll.
//
// io_uring_setup then fails with ENOSYS, as on a kernel without io_uring. This is done with a
// seccomp filter, which needs no_new_privs. DenyIOURing sets that too, so the process and its
// children cannot gain privileges from setuid programs.
func DenyIOURing() error {
	if runtime.GOARCH != "amd64" {
		return errors.New("a lab runs on x86-64 alone")
	}
	filter := []unix.SockFilter{
		// This only denies io_uring_setup for x86-64. 32-bit compat calls have another architecture
		// with other numbers and are not filtered. x32 calls have the x86-64 architecture but the
		// x32 bit in their number, so they are not filtered either. QEMU is a 64-bit program and
		// uses neither.
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 4},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 3, K: unix.AUDIT_ARCH_X86_64},
		{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: 0},
		{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, Jt: 0, Jf: 1, K: unix.SYS_IO_URING_SETUP},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)},
		{Code: unix.BPF_RET | unix.BPF_K, K: unix.SECCOMP_RET_ALLOW},
	}
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// no_new_privs applies to a thread, and seccomp needs it on the thread that installs the
	// filter.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("set no_new_privs: %w", err)
	}
	// Install the filter on every thread of the process, because any of them may start a program.
	thread, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	if errno != 0 {
		return fmt.Errorf("deny io_uring: %w", errno)
	}
	if thread != 0 {
		return fmt.Errorf("deny io_uring: thread %d cannot take the filter", thread)
	}
	runtime.KeepAlive(filter)
	return nil
}
