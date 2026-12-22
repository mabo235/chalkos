package chalkd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	hookv1 "github.com/chalkos-dev/chalkos/pkg/api/hook/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
)

// hookResultsKept is how long chalkd keeps a write hook's final result.
const hookResultsKept = 7 * 24 * time.Hour

// hookResultsDir returns the directory of the write hooks' results on STATE. It has one directory
// per run.
func (s *Server) hookResultsDir() string {
	return filepath.Join(s.Paths.StateDir, "hooks", "results")
}

// hookResultFile returns the path of the result of the run's step. Steps contain slashes, which
// PathEscape escapes.
func (s *Server) hookResultFile(run, step string) string {
	return filepath.Join(s.hookResultsDir(), url.PathEscape(run), url.PathEscape(step)+".json")
}

// maxResultName limits the escaped run and step, which are the names of a result's directory and
// file. A file name may have 255 bytes, and atomicfile's temporary file must fit. It is called
// ".<step>.json.<up to ten digits>".
const maxResultName = 255 - len(".") - len(".json") - len(".") - 10

// checkResultKey refuses a write hook's call if its run and step cannot be used as file names.
func checkResultKey(run, step string) error {
	switch {
	case run == "" || step == "":
		return errors.New("a call names its run and step, under which chalkd keeps its result")
	case run == "." || run == "..":
		return fmt.Errorf("the run %q names no run", run)
	case len(url.PathEscape(run)) > maxResultName:
		return fmt.Errorf("the run is longer than %d bytes once escaped", maxResultName)
	case len(url.PathEscape(step)) > maxResultName:
		return fmt.Errorf("the step is longer than %d bytes once escaped", maxResultName)
	}
	return nil
}

// recordedResult is the content of a result file: the hook and its final answer.
type recordedResult struct {
	Hook     string          `json:"hook"`
	Response json.RawMessage `json:"response"`
}

// hookResult returns the result recorded for the run's step, and the hook it came from. Both are
// empty if there is none. A result that cannot be read or decoded is an error: the step may already
// have run, so its hook must not run again.
func (s *Server) hookResult(run, step string) (*hookv1.RunResponse, string, error) {
	path := s.hookResultFile(run, step)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	var r recordedResult
	var resp hookv1.RunResponse
	if err = jsonfile.DecodeStrict(data, &r); err == nil {
		err = protojson.Unmarshal(r.Response, &resp)
	}
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	return &resp, r.Hook, nil
}

// recordHookResult stores resp, without its replayed field, as the result of the run's step. The
// caller must hold the step's reservation. It takes a read lock on s.hookResultsMu, so that pruning
// does not remove the run's directory during the write.
func (s *Server) recordHookResult(hook, run, step string, resp *hookv1.RunResponse) error {
	r := proto.CloneOf(resp)
	r.Replayed = false
	response, err := protojson.Marshal(r)
	if err != nil {
		return err
	}
	data, err := json.Marshal(recordedResult{Hook: hook, Response: response})
	if err != nil {
		return err
	}
	s.hookResultsMu.RLock()
	defer s.hookResultsMu.RUnlock()
	return atomicfile.WriteFile(s.hookResultFile(run, step), data, 0o600)
}

// PruneHookResults prunes the write hooks' results now and then once a day until ctx ends.
func (s *Server) PruneHookResults(ctx context.Context) {
	tick := time.NewTicker(24 * time.Hour)
	defer tick.Stop()
	for {
		if err := s.pruneHookResults(time.Now()); err != nil {
			log.Printf("prune the hooks' results: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// pruneHookResults removes the results that are older than hookResultsKept at now, and the run
// directories that become empty.
func (s *Server) pruneHookResults(now time.Time) error {
	runs, err := os.ReadDir(s.hookResultsDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, run := range runs {
		dir := filepath.Join(s.hookResultsDir(), run.Name())
		steps, err := os.ReadDir(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		left := len(steps)
		for _, step := range steps {
			info, err := step.Info()
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if now.Sub(info.ModTime()) > hookResultsKept {
				if err := os.Remove(filepath.Join(dir, step.Name())); err != nil {
					errs = append(errs, err)
					continue
				}
				left--
			}
		}
		if left == 0 {
			// The directory stays if a result was written to it in the meantime.
			s.hookResultsMu.Lock()
			if err := os.Remove(dir); err != nil && !errors.Is(err, syscall.ENOTEMPTY) {
				errs = append(errs, err)
			}
			s.hookResultsMu.Unlock()
		}
	}
	return errors.Join(errs...)
}
