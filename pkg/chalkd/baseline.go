package chalkd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"slices"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/jsonfile"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
)

// baseline is the state from before the first delivery that failed part way. Effects compare a
// delivery with it until one is applied completely, so a retry still sees what the failed one
// changed. It has the running slot's config, the rules' facts, the outputs' states and the kinds'
// hashes.
//
// It contains only what the rules may see. Secret values are hashed as in config.Redact. Facts are
// kept as their definitions specify, so the share's keys are hashes. The file is in /run, because a
// reboot starts every unit anyway.
type baseline struct {
	Documents []map[string]any         `json:"documents"`
	Facts     recordedFacts            `json:"facts"`
	Outputs   map[string]outputs.State `json:"outputs"`
	// Kinds maps each kind to the hash of its documents, from config.KindHashes.
	Kinds map[string]string `json:"kinds"`
	// Attempts are the deliveries since then, each recorded before its first change. A unit that
	// one of them restarted runs that delivery's config. A later delivery of the baseline's own
	// config must undo that.
	Attempts []baselineAttempt `json:"attempts,omitempty"`
}

// baselineAttempt is what a delivery applied, or may have applied. It has the documents with hashed
// secret values, the states of the rendered outputs, the kinds' hashes, and the facts the rules
// read after the node changed.
type baselineAttempt struct {
	Documents []map[string]any         `json:"documents"`
	Outputs   map[string]outputs.State `json:"outputs"`
	Kinds     map[string]string        `json:"kinds"`
	// Facts are recorded after the delivery's changes. They are missing if chalkd stopped before
	// that, and then every rule that reads a fact is due.
	Facts recordedFacts `json:"facts,omitempty"`
}

// baselineFact is a fact as a rule read it. It has either the value or the error that prevented
// loading it. An error says nothing about the value.
type baselineFact struct {
	Value any    `json:"value"`
	Error string `json:"error,omitempty"`
}

// recordedFacts maps the names of the facts the rules read to what a baseline or attempt recorded.
type recordedFacts map[string]baselineFact

// recordFacts loads the named facts from f.
func recordFacts(names []string, f rules.Facts) recordedFacts {
	r := recordedFacts{}
	for _, name := range names {
		v, err := f.Fact(name)
		if err != nil {
			r[name] = baselineFact{Error: err.Error()}
			continue
		}
		r[name] = baselineFact{Value: v}
	}
	return r
}

// readBaseline reads the baseline at path; found is false when there is none.
func readBaseline(path string) (b baseline, found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return baseline{}, false, nil
	}
	if err != nil {
		return baseline{}, false, err
	}
	if err := jsonfile.DecodeExact(data, &b); err != nil {
		return baseline{}, false, fmt.Errorf("%s: %w", path, err)
	}
	return b, true, nil
}

// newBaseline records old, the running slot's config, with the states of the served outputs and the
// hashes of old's kinds. It loads the named facts, which the rules read, from f.
func newBaseline(old config.Redacted, names []string, f rules.Facts, states map[string]outputs.State, kinds map[string]string) baseline {
	return baseline{Documents: old.Objects(), Facts: recordFacts(names, f), Outputs: states, Kinds: kinds}
}

// write stores the baseline at path, readable only by root.
func (b baseline) write(path string) error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, 0o600)
}

// applied returns the attempt as JSON, without its facts.
func (a baselineAttempt) applied() ([]byte, error) {
	a.Facts = nil
	return a.recorded()
}

// recorded returns the attempt as JSON after one round trip through the decoder. The decoder reads
// numbers as json.Number, so the result can be compared with an attempt read from the file.
func (a baselineAttempt) recorded() ([]byte, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	var read baselineAttempt
	if err := jsonfile.DecodeExact(data, &read); err != nil {
		return nil, err
	}
	return json.Marshal(read)
}

// maxAttempts is how many attempts a baseline keeps. The oldest are dropped first.
const maxAttempts = 16

// addAttempt adds a to the baseline at path. It returns the old file content, which the caller
// restores if the delivery is refused before it changed anything. Every delivery adds an attempt,
// even a retry or one of the baseline's own config, because it may change only facts, as a share
// does.
func addAttempt(path string, a baselineAttempt) (previous []byte, err error) {
	previous, err = os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errors.New("the delivery left no baseline")
	}
	if err != nil {
		return nil, err
	}
	var b baseline
	if err := jsonfile.DecodeExact(previous, &b); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	b.Attempts = append(b.Attempts, a)
	if n := len(b.Attempts); n > maxAttempts {
		b.Attempts = b.Attempts[n-maxAttempts:]
	}
	return previous, b.write(path)
}

// setAttemptFacts records the facts a delivery loaded after it changed the node. It stores them on
// the newest attempt in the baseline at path, which must be a, the one addAttempt added for that
// delivery. An older attempt with the same content and facts, such as an earlier try, is removed as
// a duplicate.
func setAttemptFacts(path string, a baselineAttempt, facts recordedFacts) error {
	b, found, err := readBaseline(path)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("the delivery left no baseline")
	}
	data, err := a.applied()
	if err != nil {
		return err
	}
	last := len(b.Attempts) - 1
	if last < 0 {
		return errors.New("the baseline holds no attempt of the delivery")
	}
	if od, err := b.Attempts[last].applied(); err != nil || !bytes.Equal(od, data) {
		return errors.New("the newest attempt in the baseline is not the delivery's")
	}
	b.Attempts[last].Facts = facts
	whole, err := b.Attempts[last].recorded()
	if err != nil {
		return err
	}
	older := slices.DeleteFunc(b.Attempts[:last], func(o baselineAttempt) bool {
		od, err := o.recorded()
		return err == nil && bytes.Equal(od, whole)
	})
	b.Attempts = append(older, b.Attempts[last])
	return b.write(path)
}

// documents returns the baseline's documents, which newBaseline stored redacted.
func (b baseline) documents() config.Redacted {
	return config.RedactedObjects(b.Documents)
}

// documents returns the attempt's documents, which recordAttempt stored redacted.
func (a baselineAttempt) documents() config.Redacted {
	return config.RedactedObjects(a.Documents)
}

// Fact returns the recorded value of the named fact. It returns an error for a fact that was not
// recorded, so the rules that read it are due.
func (f recordedFacts) Fact(name string) (any, error) {
	r, ok := f[name]
	switch {
	case !ok:
		return nil, errors.New("not recorded by the delivery that failed")
	case r.Error != "":
		return nil, errors.New(r.Error)
	}
	return r.Value, nil
}

// dropBaseline removes the baseline after a delivery was applied completely. If the removal fails,
// the next delivery compares with an older state and only takes more effects than it needs.
func (s *Server) dropBaseline() {
	if err := os.Remove(s.Paths.EffectsBaseline); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("remove the baseline of the effects: %v", err)
	}
}
