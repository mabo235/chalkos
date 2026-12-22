package kube

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/chalkos-dev/chalkos/pkg/fleet/v1alpha1"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// RunStore is an engine.Store that uses a Cluster's status.run. The engine's record is in
// status.run.record, and the other fields summarise it. status.run.version increases with every
// save. A save conflicts only if the record itself was changed. It does not conflict with other
// writers of the Cluster's status, such as the controller when it updates the members.
type RunStore struct {
	// Client writes the Cluster's status. Reader reads the Cluster without a cache, for example a
	// manager's API reader.
	Client client.Client
	Reader client.Reader
	Key    client.ObjectKey
	// Target is saved as status.run.target with every record. It says what the controller planned
	// the run from. It is empty for a writer such as chalkctl, which plans no target.
	Target string
	// Redact, if set, rewrites each trail entry and each free text in the record that a reader of
	// the status sees, for example to remove Secret values.
	Redact func(string) string
	// OnTrail receives each trail entry, redacted. If nil, the entries are dropped. The record
	// keeps the last line and the number of entries.
	OnTrail func(engine.TrailEntry)
	// OnSave receives each record after it was saved, redacted.
	OnSave func(ctx context.Context, rec *engine.Record)
}

var _ engine.Store = (*RunStore)(nil)

// Load reads the record in status.run. The record is redacted, as it was saved, and a resume
// continues with the redacted lines. If a Secret value happens to match part of a line, such as the
// fencing token in Reason, that line is changed too.
func (s *RunStore) Load(ctx context.Context) (*engine.Record, string, error) {
	var c v1.Cluster
	if err := s.Reader.Get(ctx, s.Key, &c); err != nil {
		return nil, "", fmt.Errorf("read the run record of Cluster %s: %w", s.Key, err)
	}
	return Record(c.Status.Run)
}

// Record returns the engine's record in status.run and its version, or nil and "" if there is none.
func Record(run *v1.ClusterRun) (*engine.Record, string, error) {
	if run == nil || run.Record == nil {
		return nil, "", nil
	}
	var rec engine.Record
	if err := json.Unmarshal(run.Record.Raw, &rec); err != nil {
		return nil, "", fmt.Errorf("the run record in status.run: %w", err)
	}
	return &rec, strconv.FormatInt(run.Version, 10), nil
}

// Save writes rec into status.run. If the record there no longer has the given version, the error
// wraps engine.ErrConflict. A conflict with another writer of the status is retried.
func (s *RunStore) Save(ctx context.Context, rec *engine.Record, version string) (string, error) {
	red, err := s.redacted(rec)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(red)
	if err != nil {
		return "", err
	}
	var saved int64
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var c v1.Cluster
		if err := s.Reader.Get(ctx, s.Key, &c); err != nil {
			return err
		}
		current, next := "", int64(1)
		if run := c.Status.Run; run != nil {
			next = run.Version + 1
			if run.Record != nil {
				current = strconv.FormatInt(run.Version, 10)
			}
		}
		if current != version {
			return engine.ErrConflict
		}
		c.Status.Run, saved = Summary(red, raw, next, s.Target), next
		return s.Client.Status().Update(ctx, &c)
	})
	switch {
	case errors.Is(err, engine.ErrConflict):
		return "", fmt.Errorf("Cluster %s: %w", s.Key, engine.ErrConflict)
	case err != nil:
		return "", fmt.Errorf("save the run record of Cluster %s: %w", s.Key, err)
	}
	if s.OnSave != nil {
		s.OnSave(ctx, red)
	}
	return strconv.FormatInt(saved, 10), nil
}

// Trail redacts the entry and passes it to OnTrail.
func (s *RunStore) Trail(_ context.Context, e engine.TrailEntry) error {
	if s.OnTrail != nil {
		e.Line = s.redact(e.Line)
		s.OnTrail(e)
	}
	return nil
}

// Summary returns the status.run for the record rec, with raw as its JSON, the given version and
// target.
func Summary(rec *engine.Record, raw []byte, version int64, target string) *v1.ClusterRun {
	run := &v1.ClusterRun{
		ID: rec.ID, Kind: string(rec.Kind), Executor: cmp.Or(rec.Executor, rec.Fence.Executor),
		State: string(rec.State), Reason: rec.Reason, Target: target, Current: rec.Current,
		Last: rec.Trail.Last, Version: version, Record: &apiextensionsv1.JSON{Raw: raw},
	}
	if rec.Fence.Generation > 0 {
		run.Fence = rec.Fence.String()
	}
	if !rec.Started.IsZero() {
		t := metav1.NewTime(rec.Started)
		run.Started = &t
	}
	if !rec.Updated.IsZero() {
		t := metav1.NewTime(rec.Updated)
		run.Updated = &t
	}
	return run
}

func (s *RunStore) redact(line string) string {
	if s.Redact == nil {
		return line
	}
	return s.Redact(line)
}

// redacted returns a copy of rec with its free text redacted. This covers its reason, its last
// trail line, the reason it started degraded, what it left open, the reason and message of its
// health, and the nodes' errors. rec itself is not changed, because the engine continues with it.
//
// Names of nodes, versions, images and sources are not redacted. A resume compares them with the
// cluster and would go wrong with a redacted one. The inputs are not redacted either, because a
// resume repeats them. Secret values reach a run through secret sources and not through flag
// values.
func (s *RunStore) redacted(rec *engine.Record) (*engine.Record, error) {
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	var out engine.Record
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if s.Redact == nil {
		return &out, nil
	}
	for _, line := range []*string{&out.Reason, &out.Trail.Last, &out.Degraded} {
		*line = s.redact(*line)
	}
	for i := range out.Open {
		out.Open[i] = s.redact(out.Open[i])
	}
	if out.Health != nil {
		out.Health.Reason, out.Health.Message = s.redact(out.Health.Reason), s.redact(out.Health.Message)
	}
	for _, st := range out.Plan {
		for _, nr := range st.Nodes {
			if nr != nil {
				nr.Error = s.redact(nr.Error)
			}
		}
	}
	return &out, nil
}
