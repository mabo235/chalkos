package chalkctl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// warnedOnce remembers what a command has already warned about, such as files, so each warning
// appears once.
type warnedOnce struct {
	mu   sync.Mutex
	seen map[string]bool
}

// first marks path as warned about and reports whether it was new. A nil receiver always reports
// true.
func (w *warnedOnce) first(path string) bool {
	if w == nil {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.seen[path] {
		return false
	}
	if w.seen == nil {
		w.seen = map[string]bool{}
	}
	w.seen[path] = true
	return true
}

// warnReadable warns, once per command, if the group or others have any permission on the regular
// file at path. holds says what the file contains, for the message. Copied or checked-out files
// often have such a mode. The file is still used. A file of another owner, such as one in the Nix
// store, gives no warning, because the user cannot chmod it.
func (a *app) warnReadable(path, holds string) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 == 0 || !ownFile(path, fi) || !a.warnedFiles.first(path) {
		return
	}
	fmt.Fprintf(a.stderr, "chalkctl: warning: %s holds %s and is readable by others (mode %04o); chmod 600 it\n", path, holds, fi.Mode().Perm())
}

// ownFile reports whether the user owns the file at path, described by fi. It is false for files in
// the Nix store, which nobody can change, not even root.
func ownFile(path string, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	return err == nil && !strings.HasPrefix(real, "/nix/store/")
}
