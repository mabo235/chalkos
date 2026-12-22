// Package askpasswordtest makes password requests like systemd's, for tests of the agents that
// answer them. A request is an ask.* file in a directory and a datagram socket, which records the
// answers.
package askpasswordtest

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Request is a request made by a test. Its files are ask.<Name> and sck.<Name>.
type Request struct {
	Name    string
	Message string
	ID      string
	Echo    bool
	Silent  bool
	// NotAfter is when the request ends, as a CLOCK_MONOTONIC time in microseconds. Zero means
	// never.
	NotAfter uint64
	// PID is the asking process. Zero means the test's own.
	PID int
	// Since is the file's modification time. Zero means now.
	Since time.Time
}

// Ask writes req into dir and returns a channel with the datagrams that its socket receives.
func Ask(t *testing.T, dir string, req Request) <-chan string {
	t.Helper()
	socket := filepath.Join(dir, "sck."+req.Name)
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	answers := make(chan string, 4)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				return
			}
			answers <- string(buf[:n])
		}
	}()
	pid := req.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Ask]\nPID=%d\nSocket=%s\nAcceptCached=0\nEcho=%d\nNotAfter=%d\nSilent=%d\nMessage=%s\n",
		pid, socket, boolInt(req.Echo), req.NotAfter, boolInt(req.Silent), req.Message)
	if req.ID != "" {
		fmt.Fprintf(&b, "Id=%s\n", req.ID)
	}
	// systemd writes a temporary file and renames it into place.
	tmp := filepath.Join(dir, "tmp."+req.Name)
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if !req.Since.IsZero() {
		if err := os.Chtimes(tmp, req.Since, req.Since); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(tmp, filepath.Join(dir, "ask."+req.Name)); err != nil {
		t.Fatal(err)
	}
	return answers
}

// Remove removes the request's file, as systemd does once the request was answered or has ended.
func Remove(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(dir, "ask."+name)); err != nil {
		t.Fatal(err)
	}
}

// Next returns the next answer. It fails the test after 20 seconds without one.
func Next(t *testing.T, answers <-chan string) string {
	t.Helper()
	select {
	case a := <-answers:
		return a
	case <-time.After(20 * time.Second):
		t.Fatal("no answer came")
		return ""
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
