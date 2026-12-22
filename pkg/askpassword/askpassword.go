// Package askpassword is a systemd password agent (docs/PASSWORD_AGENTS.md). Each password request
// is an ini file ask.* in /run/systemd/ask-password with the path of a datagram socket. The answer
// sent there is "+" followed by the password, or "-" to cancel. The asking process only accepts
// answers from root and its own user.
package askpassword

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Dir is the directory with systemd's pending password requests.
const Dir = "/run/systemd/ask-password"

// MaxPassword is the longest password, in bytes, that the asking process accepts. It reads a
// datagram of LINE_MAX bytes plus the leading "+", and drops anything longer.
const MaxPassword = 2048

// Request is one password request: the [Ask] section of its file.
type Request struct {
	// Path is the request's file.
	Path string
	// PID is the asking process, or zero when the file does not name one.
	PID int
	// Socket is the datagram socket the answer goes to.
	Socket       string
	AcceptCached bool
	// Echo allows showing the password as it is typed. Silent forbids showing even its length.
	Echo   bool
	Silent bool
	// NotAfter is when the request ends, as a CLOCK_MONOTONIC time in microseconds. Zero and the
	// largest value, systemd's infinity, both mean that it never ends.
	NotAfter uint64
	// Message is the question as systemd wrote it. It may contain any byte except a newline.
	Message string
	Icon    string
	// ID identifies what is asking, such as cryptsetup:/dev/vdb1.
	ID string
	// Since is the file's modification time, which orders the requests.
	Since time.Time
}

// Ended reports whether the request's NotAfter has passed at now, a CLOCK_MONOTONIC time.
func (r Request) Ended(now time.Duration) bool {
	if r.NotAfter == 0 || r.NotAfter == math.MaxUint64 || now < 0 {
		return false
	}
	return uint64(now/time.Microsecond) > r.NotAfter
}

// Parse reads a request's file. Like systemd's agents, it keeps a field's default when the value
// does not parse. It refuses a request without an absolute socket path.
func Parse(path string, data []byte) (Request, error) {
	r := Request{Path: path}
	section := ""
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line[0] == '#' || line[0] == ';':
			continue
		case line[0] == '[' && line[len(line)-1] == ']':
			section = line[1 : len(line)-1]
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section != "Ask" {
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch key {
		case "PID":
			if pid, err := strconv.Atoi(value); err == nil && pid > 0 {
				r.PID = pid
			}
		case "Socket":
			r.Socket = value
		case "AcceptCached":
			r.AcceptCached = parseBool(value, r.AcceptCached)
		case "Echo":
			r.Echo = parseBool(value, r.Echo)
		case "Silent":
			r.Silent = parseBool(value, r.Silent)
		case "NotAfter":
			if us, err := strconv.ParseUint(value, 10, 64); err == nil {
				r.NotAfter = us
			}
		case "Message":
			r.Message = value
		case "Icon":
			r.Icon = value
		case "Id":
			r.ID = value
		}
	}
	if !filepath.IsAbs(r.Socket) {
		return Request{}, fmt.Errorf("%s names no socket", path)
	}
	return r, nil
}

// parseBool parses the boolean values that systemd accepts, and returns def for anything else.
func parseBool(s string, def bool) bool {
	switch strings.ToLower(s) {
	case "1", "yes", "y", "true", "t", "on":
		return true
	case "0", "no", "n", "false", "f", "off":
		return false
	}
	return def
}

// Agent reads the requests in a directory. The zero value of each field selects the system's: Dir,
// the CLOCK_MONOTONIC clock, and a check whether the process is running.
type Agent struct {
	Dir   string
	Now   func() time.Duration
	Alive func(pid int) bool
}

func (a Agent) dir() string { return cmp.Or(a.Dir, Dir) }

// Pending lists the requests that wait for an answer, oldest first. It leaves out requests past
// their NotAfter, requests whose process has ended, and files that have disappeared or do not
// parse.
func (a Agent) Pending() ([]Request, error) {
	entries, err := os.ReadDir(a.dir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now, alive := a.Now, a.Alive
	if now == nil {
		now = monotonic
	}
	if alive == nil {
		alive = running
	}
	var reqs []Request
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "ask.") || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(a.dir(), e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		r, err := Parse(path, data)
		if err != nil || r.Ended(now()) || (r.PID > 0 && !alive(r.PID)) {
			continue
		}
		r.Since = info.ModTime()
		reqs = append(reqs, r)
	}
	slices.SortFunc(reqs, func(x, y Request) int {
		return cmp.Or(x.Since.Compare(y.Since), strings.Compare(x.Path, y.Path))
	})
	return reqs, nil
}

// Watch signals on the channel when requests appear in or disappear from the directory. One signal
// may stand for several changes. The channel closes when ctx ends or the directory is removed. If
// the directory is created again, call Watch again.
func (a Agent) Watch(ctx context.Context) (<-chan struct{}, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("watch %s: %w", a.dir(), err)
	}
	mask := uint32(unix.IN_CLOSE_WRITE | unix.IN_MOVED_TO | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_ONLYDIR)
	if _, err := unix.InotifyAddWatch(fd, a.dir(), mask); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("watch %s: %w", a.dir(), err)
	}
	// Go's poller handles a non-blocking descriptor, so closing the file ends a pending read.
	f := os.NewFile(uintptr(fd), "inotify")
	changes := make(chan struct{}, 1)
	stop := context.AfterFunc(ctx, func() { f.Close() })
	go func() {
		defer close(changes)
		defer stop()
		defer f.Close()
		buf := make([]byte, 64*(unix.SizeofInotifyEvent+unix.NAME_MAX+1))
		for {
			n, err := f.Read(buf)
			if err != nil {
				return
			}
			select {
			case changes <- struct{}{}:
			default:
			}
			if ignored(buf[:n]) {
				return
			}
		}
	}()
	return changes, nil
}

// ignored reports whether the inotify events include IN_IGNORED: the kernel ended the watch because
// the directory was removed.
func ignored(events []byte) bool {
	for len(events) >= unix.SizeofInotifyEvent {
		mask := binary.NativeEndian.Uint32(events[4:8])
		size := unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(events[12:16]))
		if mask&unix.IN_IGNORED != 0 {
			return true
		}
		events = events[min(size, len(events)):]
	}
	return false
}

// Answer sends the password to the request's socket. It clears its own copy of the password
// afterwards; the caller must clear password. It refuses a password longer than MaxPassword, which
// the asking process would drop.
func (r Request) Answer(password []byte) error {
	if len(password) > MaxPassword {
		return fmt.Errorf("the password is longer than %d bytes", MaxPassword)
	}
	reply := make([]byte, 0, 1+len(password))
	reply = append(append(reply, '+'), password...)
	defer clear(reply)
	return r.send(reply)
}

// Cancel tells the asking process that it will not get a password.
func (r Request) Cancel() error { return r.send([]byte("-")) }

func (r Request) send(reply []byte) error {
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: r.Socket, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.Write(reply)
	return err
}

// monotonic returns the CLOCK_MONOTONIC time, the clock that NotAfter uses.
func monotonic() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return time.Duration(ts.Nano())
}

// running reports whether the process is running. EPERM means that it runs as another user.
func running(pid int) bool {
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
