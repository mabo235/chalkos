// Package sim simulates orchestration runs of a flavor's bundle, which is its orchestration
// descriptor and hook table, against simulated clusters in virtual time.
//
// A Scenario describes the clusters, the images, the runs and the scripted answers of the hooks. It
// is a YAML or JSON file, or built in Go. Simulate runs it with the real engine against simnode
// clusters, inside a testing/synctest bubble. The Result has each run's trail and record, and the
// history of events.
//
//	sc, err := sim.Load("scenarios/upgrade.yaml")
//	...
//	r := sim.Simulate(t, sc)
//	got := r.Trail("upgrade")
//
// Triggers start runs, open and close the windows of scripted answers and health, and inject
// faults. A trigger fires at a virtual time or at an event. An event comes from a node, as simnode
// records it, from a run ("run upgrade paused", "run upgrade wave 2") or from a fault ("down
// db-2"). The nodes, hooks, runs and executors in triggers are checked before the simulation. A
// trigger that never fired is reported after it.
//
// A flavor's Model answers its hooks from CEL rules, based on state that it keeps for each cluster
// and node. It reacts to the nodes' events, and checks invariants after every event. A scenario's
// scripted answers take precedence for the calls they match.
//
// A trigger can stop a run, crash its executor or let its lease lapse. A later run can resume it
// from the record in its executor's store, as chalkctl --resume does.
//
// An exploration (Explore) runs a scenario with many seeds. Each seed injects faults at the rates
// in the scenario's explore. Every decision depends only on the seed and a stable name for its
// point.
//
// Built-in invariants are checked in every simulation, unless a scenario disables them. Breaking
// one is a problem of the simulation:
//   - Runs make progress and end.
//   - The simulation does not deadlock.
//   - A run takes nodes of only one wave at a time.
//   - A crashed executor reaches no node.
//   - The fences that a node accepts never go back.
//   - No node stays held without being listed in a run's record.
//
// A scenario's expectations are facts that the simulation must show, such as a hook called before
// an event, the order of events, the waves, the rebooted nodes or how a run ended. Result.Expect
// checks the same expectations from Go. A golden file has the expected trails, and go test -update
// rewrites it.
package sim

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/hook"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/orchestration"
	"github.com/chalkos-dev/chalkos/pkg/sdk/engine"
)

// APIVersion and Kind are the apiVersion and kind of a scenario file.
const (
	APIVersion = "sim.chalkos.dev/v1alpha1"
	Kind       = "Scenario"
)

// Scenario describes a simulation: clusters of nodes, their images, the runs on them, and the
// answers of the hooks. Relative paths start at the scenario file's directory, as Load resolves
// them. For a Scenario built in Go they start at the working directory.
type Scenario struct {
	// APIVersion and Kind must be set in a file. A Scenario built in Go leaves them empty.
	APIVersion string `yaml:"apiVersion,omitempty" json:"apiVersion,omitempty"`
	Kind       string `yaml:"kind,omitempty" json:"kind,omitempty"`
	Name       string `yaml:"name,omitempty" json:"name,omitempty"`
	// Bundle is the directory of the bundle under test, with its orchestration.json and hooks.json.
	// Every image has this bundle, unless it sets its own.
	Bundle string `yaml:"bundle,omitempty" json:"bundle,omitempty"`
	// ModelFile is the file with the flavor's Model. Load reads it into Model. A Scenario built in
	// Go sets Model directly.
	ModelFile string    `yaml:"model,omitempty" json:"model,omitempty"`
	Model     *Model    `yaml:"-" json:"-"`
	Clusters  []Cluster `yaml:"clusters" json:"clusters"`
	Images    []Image   `yaml:"images,omitempty" json:"images,omitempty"`
	Runs      []Run     `yaml:"runs" json:"runs"`
	// Hooks script the answers of hooks, and Health those of the cluster health hooks. Faults are
	// what goes wrong.
	Hooks  []Answer `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Health []Health `yaml:"health,omitempty" json:"health,omitempty"`
	Faults []Fault  `yaml:"faults,omitempty" json:"faults,omitempty"`
	// Expect are the facts that the simulation must show. Golden is the file with the expected
	// trails, which go test -update rewrites.
	Expect []Expectation `yaml:"expect,omitempty" json:"expect,omitempty"`
	Golden string        `yaml:"golden,omitempty" json:"golden,omitempty"`
	// Disable turns off built-in invariants. It maps their names to the reasons.
	Disable map[string]string `yaml:"disable,omitempty" json:"disable,omitempty"`
	// Stall is how long a run may go without a change. Horizon is how long it may take to end. If
	// they are zero, DefaultStall and DefaultHorizon apply.
	Stall   time.Duration `yaml:"stall,omitempty" json:"stall,omitempty"`
	Horizon time.Duration `yaml:"horizon,omitempty" json:"horizon,omitempty"`
	// Boot is the range of boot times, such as [30s, 90s], drawn for each reboot from the seed.
	// Latency is the range for each request. By default there is no delay. In an exploration, the
	// defaults are [30s, 90s] and [1ms, 40ms].
	Boot    []time.Duration `yaml:"boot,omitempty" json:"boot,omitempty"`
	Latency []time.Duration `yaml:"latency,omitempty" json:"latency,omitempty"`
	// Explore turns the scenario into an exploration, which the function Explore runs.
	Explore *ExploreSpec `yaml:"explore,omitempty" json:"explore,omitempty"`
}

// Cluster is a simulated cluster: its nodes, the image they run, and the documents they get.
type Cluster struct {
	Name string `yaml:"name" json:"name"`
	// Image is the image of every node that does not set its own. If it is empty, the nodes run an
	// image with the bundle under test and without facts.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// Config is the file with the documents that every node runs and gets, unless the node sets its
	// own.
	Config string `yaml:"config,omitempty" json:"config,omitempty"`
	// State overrides the defaults of the model's cluster state.
	State map[string]any `yaml:"state,omitempty" json:"state,omitempty"`
	Nodes []Node         `yaml:"nodes" json:"nodes"`
	// From is the file of a run record, in chalkctl's format. The cluster starts in the state of
	// that record: the nodes have its fence, and the images that its upgrade staged, activated or
	// booted. The record is also in the store of its executor, so a run can resume it by the
	// cluster's name.
	From string `yaml:"from,omitempty" json:"from,omitempty"`
}

// Node is a node of a cluster. With Group, it is a group of nodes that share the other fields.
type Node struct {
	Name  string `yaml:"name,omitempty" json:"name,omitempty"`
	Group *Group `yaml:"group,omitempty" json:"group,omitempty"`
	// Image overrides the cluster's Image for the node.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// Config overrides the cluster's Config. It is the file with the documents that the node gets.
	// Running is the file with those it runs, if they differ.
	Config  string `yaml:"config,omitempty" json:"config,omitempty"`
	Running string `yaml:"running,omitempty" json:"running,omitempty"`
	// Facts are the answer of the node's facts hook, which is node.status of its flavor. HookFacts
	// replace them for individual hooks, such as a cluster health hook or a plan hook.
	Facts     map[string]any            `yaml:"facts,omitempty" json:"facts,omitempty"`
	HookFacts map[string]map[string]any `yaml:"hookFacts,omitempty" json:"hookFacts,omitempty"`
	// State overrides the defaults of the model's node state.
	State map[string]any `yaml:"state,omitempty" json:"state,omitempty"`
	// Materials are the materials on the node at the start. Its status reports them, and
	// node.materials reads them. A delivery of materials replaces them.
	Materials *Materials `yaml:"materials,omitempty" json:"materials,omitempty"`
}

// Materials describes the materials on a node: their cluster, the store version they come from, and
// each material by name. An empty cluster means the scenario's cluster.
type Materials struct {
	Cluster      string              `yaml:"cluster,omitempty" json:"cluster,omitempty"`
	StoreVersion uint64              `yaml:"storeVersion,omitempty" json:"storeVersion,omitempty"`
	Materials    map[string]Material `yaml:"materials" json:"materials"`
}

// Material describes a material on a node, as in the node's status:
//   - its type
//   - whether the node has the key, for an x509-ca, a signing-key or a leaf
//   - the validity of the certificate, for an x509-ca or a leaf
//   - the name of a named-symmetric-key
//   - how many values it accepts besides the current one
//   - its digest, by default the SHA-256 of its name and type
type Material struct {
	Type      string     `yaml:"type" json:"type"`
	Key       *bool      `yaml:"key,omitempty" json:"key,omitempty"`
	NotBefore *time.Time `yaml:"notBefore,omitempty" json:"notBefore,omitempty"`
	NotAfter  *time.Time `yaml:"notAfter,omitempty" json:"notAfter,omitempty"`
	KeyName   string     `yaml:"keyName,omitempty" json:"keyName,omitempty"`
	Accepted  int        `yaml:"accepted,omitempty" json:"accepted,omitempty"`
	Digest    string     `yaml:"digest,omitempty" json:"digest,omitempty"`
}

// status returns what the node's status reports for m. cluster applies if m does not set one.
func (m *Materials) status(cluster string) *nodev1.MaterialsStatus {
	if m == nil {
		return nil
	}
	if m.Cluster != "" {
		cluster = m.Cluster
	}
	index := materials.Index{Cluster: cluster, StoreVersion: m.StoreVersion, Materials: map[string]materials.IndexEntry{}}
	for name, mat := range m.Materials {
		digest := mat.Digest
		if digest == "" {
			sum := sha256.Sum256([]byte(name + "\x00" + mat.Type))
			digest = "sha256:" + hex.EncodeToString(sum[:])
		}
		index.Materials[name] = materials.IndexEntry{Type: materials.Type(mat.Type), Digest: digest, Key: mat.Key, NotBefore: mat.NotBefore, NotAfter: mat.NotAfter, KeyName: mat.KeyName, Accepted: mat.Accepted}
	}
	return index.Status()
}

// Group stands for Count nodes. Name is the format of their names, such as "w%03d", and gets their
// number, starting at 1.
type Group struct {
	Name  string `yaml:"name" json:"name"`
	Count int    `yaml:"count" json:"count"`
}

// Image is an image that nodes run or that an upgrade gives them.
type Image struct {
	Name string `yaml:"name" json:"name"`
	// Bundle is the directory of the image's bundle, if it differs from the bundle under test.
	Bundle string `yaml:"bundle,omitempty" json:"bundle,omitempty"`
	// Facts are the image's flavor facts, which expressions read as node.image.
	Facts map[string]any `yaml:"facts,omitempty" json:"facts,omitempty"`
	// Root is the image's root hash in hex. By default it is the SHA-256 of the image's name. A
	// trail shows the first twelve digits for an image without a name.
	Root string `yaml:"root,omitempty" json:"root,omitempty"`
}

// Run is a run on a cluster by one executor.
type Run struct {
	Name    string `yaml:"name" json:"name"`
	Cluster string `yaml:"cluster" json:"cluster"`
	// Executor is the name of the run's executor. By default it is the run's name.
	Executor string      `yaml:"executor,omitempty" json:"executor,omitempty"`
	Kind     engine.Kind `yaml:"kind" json:"kind"`
	// Image is the image that an upgrade gives the nodes.
	Image string `yaml:"image,omitempty" json:"image,omitempty"`
	// Nodes are the nodes that the run changes, by default all nodes of the cluster. A reboot needs
	// exactly one.
	Nodes []string `yaml:"nodes,omitempty" json:"nodes,omitempty"`
	// At is when the run starts.
	At    Trigger `yaml:"at,omitempty" json:"at,omitzero"`
	Flags Flags   `yaml:"flags,omitempty" json:"flags,omitzero"`
	// Stop asks the run to stop at its next safe point, like Ctrl-C. Crash kills its executor: from
	// that instant its view refuses every call, later saves of the record are lost, and its context
	// ends. From LeaseLapses on, the run's lease fails.
	Stop        Trigger `yaml:"stop,omitempty" json:"stop,omitzero"`
	Crash       Trigger `yaml:"crash,omitempty" json:"crash,omitzero"`
	LeaseLapses Trigger `yaml:"leaseLapses,omitempty" json:"leaseLapses,omitzero"`
	// Store selects the run's store. With StoreOwn, the default, each executor has its own store,
	// as on separate machines, and only the nodes' fences decide between executors. With
	// StoreShared, the runs share the cluster's store, like several processes on one machine, and
	// take its run lock one after the other.
	Store string `yaml:"store,omitempty" json:"store,omitempty"`
	// Target is the material or group that a rotation rotates.
	Target string `yaml:"target,omitempty" json:"target,omitempty"`
	// Resume is the name of the run to resume, as with chalkctl --resume. This run loads the record
	// from the executor's store and continues it. It takes its cluster, executor, kind, image,
	// nodes, flags and hand-over from the resumed run, unless it sets them.
	Resume string `yaml:"resume,omitempty" json:"resume,omitempty"`
	// HandOver says what the infrastructure does with the node of a disruption. A disrupt run needs
	// it, and no other kind accepts it.
	HandOver *HandOver `yaml:"handOver,omitempty" json:"handOver,omitempty"`
}

// HandOver describes the simulated interruption of a disruption.
type HandOver struct {
	// Do is HandOverReboot, HandOverKeep or HandOverWithdraw.
	Do string `yaml:"do" json:"do"`
	// For is how long the interruption lasts before HandOver returns.
	For time.Duration `yaml:"for,omitempty" json:"for,omitempty"`
}

// What the infrastructure can do with a node that it was handed.
const (
	// HandOverReboot reboots the node in place, like firmware servicing.
	HandOverReboot = "reboot"
	// HandOverKeep does not reboot the node, like a live migration.
	HandOverKeep = "keep"
	// HandOverWithdraw withdraws the request before approval, so the node is never handed over.
	HandOverWithdraw = "withdraw"
)

// The kinds of store that a run can use.
const (
	StoreOwn    = "own"
	StoreShared = "shared"
)

// runs returns the scenario's runs. A resume is completed with the settings of the run it resumes.
func (sc Scenario) runs() []Run {
	byName := map[string]Run{}
	for _, r := range sc.Runs {
		byName[r.Name] = r
	}
	out := slices.Clone(sc.Runs)
	for i := range out {
		r := &out[i]
		// A resume can itself be resumed, so follow the chain. seen stops a loop.
		seen := map[string]bool{}
		for from, ok := byName[r.Resume]; ok && !seen[from.Name]; from, ok = byName[from.Resume] {
			seen[from.Name] = true
			r.Cluster = cmpOr(r.Cluster, from.Cluster)
			r.Executor = cmpOr(r.Executor, from.Executor)
			if r.Kind == "" {
				r.Kind = from.Kind
			}
			r.Image = cmpOr(r.Image, from.Image)
			r.Store = cmpOr(r.Store, from.Store)
			if r.Nodes == nil {
				r.Nodes = from.Nodes
			}
			if reflect.ValueOf(r.Flags).IsZero() {
				r.Flags = from.Flags
			}
			if r.HandOver == nil {
				r.HandOver = from.HandOver
			}
			if r.Executor == "" {
				r.Executor = from.executor()
			}
		}
	}
	return out
}

// Flags are the command-line flags of a run.
type Flags struct {
	MaxUnavailable  int    `yaml:"maxUnavailable,omitempty" json:"maxUnavailable,omitempty"`
	AllowDisruption bool   `yaml:"allowDisruption,omitempty" json:"allowDisruption,omitempty"`
	AllowDegraded   string `yaml:"allowDegraded,omitempty" json:"allowDegraded,omitempty"`
	// MaxPause and Timeout default to those of the engine. Until says how far the run takes its
	// nodes.
	MaxPause time.Duration `yaml:"maxPause,omitempty" json:"maxPause,omitempty"`
	Timeout  time.Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Until    engine.Until  `yaml:"until,omitempty" json:"until,omitempty"`
	// Set has the --set values, by flavor and flag.
	Set map[string]map[string]any `yaml:"set,omitempty" json:"set,omitempty"`
}

// Window is the time in which a scripted answer applies. It starts at From and lasts for Lasting or
// until Until. The zero Window covers the whole simulation.
type Window struct {
	From    Trigger       `yaml:"from,omitempty" json:"from,omitzero"`
	Lasting time.Duration `yaml:"lasting,omitempty" json:"lasting,omitempty"`
	Until   Trigger       `yaml:"until,omitempty" json:"until,omitzero"`
}

// IsZero reports whether the window covers the whole simulation.
func (w Window) IsZero() bool { return w.From.IsZero() && w.Lasting == 0 && w.Until.IsZero() }

// Answer scripts the answers of a hook. It applies to calls on the node On and for Target, and an
// empty field matches any node. Each call takes the next answer, and the last one repeats. If
// several entries match a call, the latest one answers.
//
// An answer is "OK [message]", "RETRY [delay [message]]", "DENIED REASON [message]", "FAILED
// [message]" or "HANG".
type Answer struct {
	Hook    string   `yaml:"hook" json:"hook"`
	On      string   `yaml:"on,omitempty" json:"on,omitempty"`
	Target  string   `yaml:"target,omitempty" json:"target,omitempty"`
	Answers []string `yaml:"answers" json:"answers"`
	Window  `yaml:",inline" json:",inline"`
}

// Health scripts the answers of all cluster health hooks of the descriptor, on whichever node the
// engine asks. It has either one Answer, or Answers that each node gives in order, with the last
// one repeating.
type Health struct {
	Answer  string   `yaml:"answer,omitempty" json:"answer,omitempty"`
	Answers []string `yaml:"answers,omitempty" json:"answers,omitempty"`
	Window  `yaml:",inline" json:",inline"`
}

// FaultKind says what goes wrong with a node.
type FaultKind string

// The kinds of faults.
const (
	// Down makes the node unreachable, although it keeps running. With From, only one executor
	// cannot reach it.
	Down FaultKind = "down"
	// BootFails makes the node unhealthy after a boot. FallsBack makes it come up on the image it
	// ran before. BootHangs makes it never come up.
	BootFails FaultKind = "bootFails"
	FallsBack FaultKind = "fallsBack"
	BootHangs FaultKind = "bootHangs"
	// LoseAnswers affects the next Count calls: the node takes them, but their answers are lost.
	// Unreached makes the next Count calls not reach the node.
	LoseAnswers FaultKind = "loseAnswers"
	Unreached   FaultKind = "unreached"
	// SlowPull makes the pull of an upgrade take Lasting.
	SlowPull FaultKind = "slowPull"
	// DeactivateFails makes DeactivateImage fail.
	DeactivateFails FaultKind = "deactivateFails"
)

var faultKinds = []FaultKind{Down, BootFails, FallsBack, BootHangs, LoseAnswers, Unreached, SlowPull, DeactivateFails}

// Fault is something that goes wrong with a node. It starts at At and ends after Lasting, or never
// if Lasting is zero.
type Fault struct {
	Node    string        `yaml:"node" json:"node"`
	Do      FaultKind     `yaml:"do" json:"do"`
	At      Trigger       `yaml:"at,omitempty" json:"at,omitzero"`
	Lasting time.Duration `yaml:"lasting,omitempty" json:"lasting,omitempty"`
	Count   int           `yaml:"count,omitempty" json:"count,omitempty"`
	// From is the executor that cannot reach a Down node. If it is empty, no executor can.
	From string `yaml:"from,omitempty" json:"from,omitempty"`
}

// Load reads the scenario file at path, as YAML or JSON. Decoding is strict: an unknown field, a
// second document or a wrong type is an error with its line. Relative paths in the file become
// relative to its directory. Load does not check the scenario against its bundle. Validate and
// Simulate do that.
func Load(path string) (Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Scenario{}, err
	}
	sc, err := Decode(data)
	if err != nil {
		return Scenario{}, fmt.Errorf("%s: %w", path, err)
	}
	sc.Resolve(filepath.Dir(path))
	if sc.ModelFile != "" {
		if sc.Model, err = LoadModel(sc.ModelFile); err != nil {
			return Scenario{}, fmt.Errorf("%s: model: %w", path, err)
		}
	}
	return sc, nil
}

// Decode reads a scenario as Load does, but does not resolve its paths.
func Decode(data []byte) (Scenario, error) {
	var sc Scenario
	if err := yaml.Load(data, &sc, yaml.WithKnownFields(), yaml.WithUniqueKeys(), yaml.WithSingleDocument()); err != nil {
		return Scenario{}, err
	}
	if rest := bytes.SplitN(data, []byte("\n---"), 2); len(rest) == 2 && len(bytes.TrimSpace(rest[1])) > 0 {
		return Scenario{}, errors.New("a scenario file holds one document")
	}
	if sc.APIVersion != APIVersion {
		return Scenario{}, fmt.Errorf("apiVersion: %q is not %s", sc.APIVersion, APIVersion)
	}
	if sc.Kind != Kind {
		return Scenario{}, fmt.Errorf("kind: %q is not %s", sc.Kind, Kind)
	}
	return sc, nil
}

// Resolve makes the scenario's relative paths relative to dir. Load calls it with the file's
// directory.
func (sc *Scenario) Resolve(dir string) {
	join := func(p *string) {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(dir, *p)
		}
	}
	join(&sc.Bundle)
	join(&sc.Golden)
	join(&sc.ModelFile)
	for i := range sc.Images {
		join(&sc.Images[i].Bundle)
	}
	for i := range sc.Clusters {
		c := &sc.Clusters[i]
		join(&c.Config)
		join(&c.From)
		for j := range c.Nodes {
			join(&c.Nodes[j].Config)
			join(&c.Nodes[j].Running)
		}
	}
}

// bundle has the files of a bundle, and what the scenario's checks need from them.
type bundle struct {
	orch, hooks []byte
	// secrets is the image's secrets.json with the declarations for a rotation, or nil without one.
	secrets []byte
	table   *hook.Table
	// health are the descriptor's cluster health hooks.
	health []string
}

// loadBundle reads the bundle from dir.
func loadBundle(dir string) (*bundle, error) {
	b := &bundle{}
	var err error
	if b.orch, err = os.ReadFile(filepath.Join(dir, orchestration.File)); err != nil {
		return nil, err
	}
	if b.hooks, err = os.ReadFile(filepath.Join(dir, "hooks.json")); err != nil {
		return nil, err
	}
	if b.secrets, err = os.ReadFile(filepath.Join(dir, "secrets.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if b.table, err = hook.ParseTable(b.hooks); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	loaded, err := orchestration.Load(b.orch, b.hooks)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if d := loaded.Descriptor; d != nil && d.Health != nil {
		for _, step := range d.Health.Cluster {
			if !slices.Contains(b.health, step.Hook) {
				b.health = append(b.health, step.Hook)
			}
		}
	}
	return b, nil
}

// world has everything that a scenario can refer to: the bundles and their hooks, the nodes of each
// cluster, the cluster of each node, the runs and the executors. Validate builds it.
type world struct {
	under  *bundle
	images map[string]*bundle
	// model is the scenario's compiled model, or nil. records are the run records that clusters
	// start from.
	model   *compiled
	records map[string]*engine.Record
	// health are the cluster health hooks of all bundles.
	health    map[string]bool
	nodes     map[string][]string
	clusterOf map[string]string
	hooks     map[string]bool
	runs      map[string]Run
	executors map[string]bool
}

// errs collects the errors of a scenario. Each has the path of its field.
type errs []error

func (e *errs) add(path, format string, args ...any) {
	*e = append(*e, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

// Validate checks the scenario itself and against its bundles. Every name must exist, every trigger
// must select events that can happen, and the runs, answers and faults must be complete. The error
// lists all problems with the paths of their fields, such as "runs[0].image: no image acmedb-3".
func (sc Scenario) Validate() error {
	_, _, err := sc.expanded()
	return err
}

// startsFromRecord reports whether name is a cluster of sc that starts from a record.
func startsFromRecord(sc Scenario, name string) bool {
	return slices.ContainsFunc(sc.Clusters, func(c Cluster) bool { return c.Name == name && c.From != "" })
}

// expanded returns the scenario completed from its records, and its world.
func (sc Scenario) expanded() (Scenario, *world, error) {
	sc, records, err := sc.expand()
	if err != nil {
		return sc, nil, err
	}
	w, err := sc.world()
	if w != nil {
		w.records = records
	}
	return sc, w, err
}

// world validates the scenario and returns what it can refer to.
func (sc Scenario) world() (*world, error) {
	if sc.Bundle == "" {
		return nil, errors.New("bundle: no bundle under test")
	}
	under, err := loadBundle(sc.Bundle)
	if err != nil {
		return nil, fmt.Errorf("bundle: %w", err)
	}
	w := &world{under: under, images: map[string]*bundle{}, health: map[string]bool{}, nodes: map[string][]string{}, clusterOf: map[string]string{},
		hooks: map[string]bool{}, runs: map[string]Run{}, executors: map[string]bool{}}
	var e errs
	for name := range under.table.Hooks {
		w.hooks[name] = true
	}
	for _, h := range under.health {
		w.health[h] = true
	}
	for i, img := range sc.Images {
		path := fmt.Sprintf("images[%d]", i)
		switch _, dup := w.images[img.Name]; {
		case img.Name == "":
			e.add(path+".name", "an image needs a name")
		case dup:
			e.add(path+".name", "a second image %s", img.Name)
		}
		b := under
		if img.Bundle != "" {
			if b, err = loadBundle(img.Bundle); err != nil {
				e.add(path+".bundle", "%v", err)
				b = under
			}
			for name := range b.table.Hooks {
				w.hooks[name] = true
			}
			for _, h := range b.health {
				w.health[h] = true
			}
		}
		w.images[img.Name] = b
		if _, err := hex.DecodeString(img.Root); err != nil || img.Root != "" && len(img.Root) != 2*sha256.Size {
			e.add(path+".root", "%q is not %d hex digits", img.Root, 2*sha256.Size)
		}
	}
	image := func(path, name string) {
		if _, ok := w.images[name]; name != "" && !ok {
			e.add(path, "no image %s", name)
		}
	}
	if len(sc.Clusters) == 0 {
		e.add("clusters", "the scenario has no cluster")
	}
	for i, c := range sc.Clusters {
		path := fmt.Sprintf("clusters[%d]", i)
		switch _, dup := w.nodes[c.Name]; {
		case c.Name == "":
			e.add(path+".name", "a cluster needs a name")
		case dup:
			e.add(path+".name", "a second cluster %s", c.Name)
		}
		image(path+".image", c.Image)
		names, nerrs := c.names()
		for _, err := range nerrs {
			e.add(path, "%v", err)
		}
		if len(names) == 0 {
			e.add(path+".nodes", "the cluster has no nodes")
		}
		for _, n := range names {
			if other, ok := w.clusterOf[n]; ok && other != c.Name {
				e.add(path+".nodes", "node %s is a node of cluster %s as well", n, other)
			}
			w.clusterOf[n] = c.Name
		}
		w.nodes[c.Name] = names
		for j, n := range c.Nodes {
			npath := fmt.Sprintf("%s.nodes[%d]", path, j)
			image(npath+".image", n.Image)
			for h := range n.HookFacts {
				if !w.hooks[h] {
					e.add(npath+".hookFacts."+h, "no hook %s", h)
				}
			}
			if c.Config == "" && n.Config == "" {
				e.add(npath+".config", "neither the node nor its cluster gives a config")
			}
		}
	}
	for i, r := range sc.runs() {
		path := fmt.Sprintf("runs[%d]", i)
		if _, ok := w.runs[r.Resume]; r.Resume != "" && (!ok || r.Resume == r.Name) && !startsFromRecord(sc, r.Resume) {
			e.add(path+".resume", "no run %s before it, nor a cluster from a record, to resume", r.Resume)
		}
		switch _, dup := w.runs[r.Name]; {
		case r.Name == "":
			e.add(path+".name", "a run needs a name")
		case dup:
			e.add(path+".name", "a second run %s", r.Name)
		}
		w.runs[r.Name] = r
		w.executors[r.executor()] = true
		nodes, ok := w.nodes[r.Cluster]
		if !ok {
			e.add(path+".cluster", "no cluster %q", r.Cluster)
		}
		for _, n := range r.Nodes {
			if ok && !slices.Contains(nodes, n) {
				e.add(path+".nodes", "no node %s in cluster %s", n, r.Cluster)
			}
		}
		switch r.Kind {
		case engine.KindUpgrade:
			if r.Image == "" {
				e.add(path+".image", "an upgrade needs an image")
			}
			image(path+".image", r.Image)
		case engine.KindReboot:
			if len(r.Nodes) != 1 {
				e.add(path+".nodes", "a reboot reboots one node, not %d", len(r.Nodes))
			}
		case engine.KindDisrupt:
			if len(r.Nodes) != 1 {
				e.add(path+".nodes", "a disruption takes one node, not %d", len(r.Nodes))
			}
			switch {
			case r.HandOver == nil:
				e.add(path+".handOver", "a disruption needs handOver")
			case !slices.Contains([]string{HandOverReboot, HandOverKeep, HandOverWithdraw}, r.HandOver.Do):
				e.add(path+".handOver.do", "%q is not reboot, keep or withdraw", r.HandOver.Do)
			}
		case engine.KindDeliver, engine.KindRollback:
		case KindRotate, KindBringUp:
			if under.secrets == nil {
				e.add(path+".kind", "a %s needs the bundle's secrets.json", r.Kind)
			}
		default:
			e.add(path+".kind", "%q is not upgrade, reboot, disrupt, deliver, rollback, rotate or bring-up", r.Kind)
		}
		if r.Kind != engine.KindDisrupt && r.HandOver != nil {
			e.add(path+".handOver", "only a disrupt run takes handOver")
		}
		if (r.Kind == KindRotate) != (r.Target != "") {
			e.add(path+".target", "a rotation, and only a rotation, names the material or group it rotates")
		}
		if r.Store != "" && r.Store != StoreOwn && r.Store != StoreShared {
			e.add(path+".store", "%q is not own or shared", r.Store)
		}
		if r.Kind != engine.KindUpgrade && r.Image != "" {
			e.add(path+".image", "only an upgrade takes an image")
		}
	}
	if len(sc.Runs) == 0 {
		e.add("runs", "the scenario has no run")
	}
	// Check the triggers last, once every run and executor is known.
	for i, r := range sc.Runs {
		w.trigger(&e, fmt.Sprintf("runs[%d].at", i), r.At)
		w.trigger(&e, fmt.Sprintf("runs[%d].stop", i), r.Stop)
		w.trigger(&e, fmt.Sprintf("runs[%d].crash", i), r.Crash)
		w.trigger(&e, fmt.Sprintf("runs[%d].leaseLapses", i), r.LeaseLapses)
	}
	for i, a := range sc.Hooks {
		path := fmt.Sprintf("hooks[%d]", i)
		if !w.hooks[a.Hook] {
			e.add(path+".hook", "no hook %q in the bundles", a.Hook)
		}
		w.node(&e, path+".on", a.On)
		w.node(&e, path+".target", a.Target)
		w.answers(&e, path+".answers", a.Answers)
		w.window(&e, path, a.Window)
	}
	for i, h := range sc.Health {
		path := fmt.Sprintf("health[%d]", i)
		if len(w.health) == 0 {
			e.add(path, "the bundles' descriptors have no cluster health hook")
		}
		switch {
		case (h.Answer == "") == (len(h.Answers) == 0):
			e.add(path, "takes answer or answers")
		case h.Answer != "":
			w.answers(&e, path+".answer", []string{h.Answer})
		default:
			w.answers(&e, path+".answers", h.Answers)
		}
		w.window(&e, path, h.Window)
	}
	for i, f := range sc.Faults {
		path := fmt.Sprintf("faults[%d]", i)
		if f.Node == "" {
			e.add(path+".node", "a fault needs a node")
		}
		w.node(&e, path+".node", f.Node)
		if !slices.Contains(faultKinds, f.Do) {
			e.add(path+".do", "%q is not one of %v", f.Do, faultKinds)
		}
		if f.From != "" && !w.executors[f.From] {
			e.add(path+".from", "no executor %s", f.From)
		}
		if f.From != "" && f.Do != Down {
			e.add(path+".from", "only down takes from")
		}
		if (f.Count > 0) != (f.Do == LoseAnswers || f.Do == Unreached) {
			e.add(path+".count", "loseAnswers and unreached take a count, and only they")
		}
		if f.Do == SlowPull && f.Lasting == 0 {
			e.add(path+".lasting", "slowPull takes how long the pull lasts")
		}
		w.trigger(&e, path+".at", f.At)
	}
	model := sc.Model
	if model == nil && sc.ModelFile != "" {
		if model, err = LoadModel(sc.ModelFile); err != nil {
			e.add("model", "%v", err)
		}
	}
	if model != nil {
		c, err := model.compile(w.hooks, under.table.Flavor)
		if err != nil {
			e = append(e, err)
		}
		w.model = c
	}
	for i, c := range sc.Clusters {
		path := fmt.Sprintf("clusters[%d]", i)
		w.state(&e, path+".state", c.State, func(m *Model) map[string]any { return m.State.Cluster }, model)
		for j, n := range c.Nodes {
			w.state(&e, fmt.Sprintf("%s.nodes[%d].state", path, j), n.State, func(m *Model) map[string]any { return m.State.Node }, model)
		}
	}
	for i, x := range sc.Expect {
		w.expectation(&e, fmt.Sprintf("expect[%d]", i), x)
	}
	for name, why := range sc.Disable {
		if !slices.Contains(builtins, name) {
			e.add("disable."+name, "no built-in invariant %s among %v", name, builtins)
		}
		if why == "" {
			e.add("disable."+name, "says why it is off")
		}
	}
	if sc.Stall < 0 || sc.Horizon < 0 {
		e.add("stall", "stall and horizon are not negative")
	}
	for name, d := range map[string][]time.Duration{"boot": sc.Boot, "latency": sc.Latency} {
		if len(d) > 2 || len(d) == 2 && d[1] < d[0] {
			e.add(name, "takes a duration or a range [from, to]")
		}
	}
	if sc.Explore != nil {
		sc.Explore.check(&e)
	}
	if len(e) > 0 {
		return nil, errors.Join(e...)
	}
	return w, nil
}

// state checks that a scenario only sets state that the model declares.
func (w *world) state(e *errs, path string, state map[string]any, declared func(*Model) map[string]any, m *Model) {
	if len(state) == 0 {
		return
	}
	if m == nil {
		e.add(path, "state needs a model")
		return
	}
	for k := range state {
		if _, ok := declared(m)[k]; !ok {
			e.add(path+"."+k, "the model's state declares no %s", k)
		}
	}
}

// names returns the names of the cluster's nodes, with the groups expanded, and the errors in its
// node entries.
func (c Cluster) names() ([]string, []error) {
	var names []string
	var errs []error
	seen := map[string]bool{}
	add := func(j int, name string) {
		if seen[name] {
			errs = append(errs, fmt.Errorf("nodes[%d]: a second node %s", j, name))
		}
		seen[name] = true
		names = append(names, name)
	}
	for j, n := range c.Nodes {
		switch {
		case (n.Name == "") == (n.Group == nil):
			errs = append(errs, fmt.Errorf("nodes[%d]: takes name or group", j))
		case n.Group != nil:
			if n.Group.Count < 1 || !strings.Contains(n.Group.Name, "%") {
				errs = append(errs, fmt.Errorf("nodes[%d].group: takes a name with a %% verb and a count from 1", j))
				continue
			}
			for k := range n.Group.Count {
				add(j, fmt.Sprintf(n.Group.Name, k+1))
			}
		default:
			add(j, n.Name)
		}
	}
	return names, errs
}

// executor returns the name of the run's executor.
func (r Run) executor() string {
	if r.Executor != "" {
		return r.Executor
	}
	return r.Name
}

// node checks a field with the name of a node. An empty name stands for any node.
func (w *world) node(e *errs, path, name string) {
	if _, ok := w.clusterOf[name]; name != "" && !ok {
		e.add(path, "no node %s", name)
	}
}

// answers checks scripted answers.
func (w *world) answers(e *errs, path string, answers []string) {
	if len(answers) == 0 {
		e.add(path, "no answers")
	}
	for i, a := range answers {
		if word, _, _ := strings.Cut(a, " "); !slices.Contains(results, word) {
			e.add(fmt.Sprintf("%s[%d]", path, i), "%q is not %s", a, strings.Join(results, ", "))
		}
	}
}

// window checks a window: its triggers must be valid, and only one of Lasting and Until may be set.
func (w *world) window(e *errs, path string, win Window) {
	if win.Lasting != 0 && !win.Until.IsZero() {
		e.add(path, "takes lasting or until, not both")
	}
	w.trigger(e, path+".from", win.From)
	w.trigger(e, path+".until", win.Until)
}

// trigger checks that a trigger's selector only uses names that the scenario has.
func (w *world) trigger(e *errs, path string, t Trigger) {
	s := t.Event
	if s == nil {
		return
	}
	w.node(e, path, s.Node)
	w.node(e, path, s.Target)
	if s.Hook != "" && !w.hooks[s.Hook] {
		e.add(path, "no hook %q in the bundles", s.Hook)
	}
	if s.Executor != "" && !w.executors[s.Executor] {
		e.add(path, "no executor %s among %v", s.Executor, slices.Sorted(maps.Keys(w.executors)))
	}
	if s.Run != "" {
		if _, ok := w.runs[s.Run]; !ok {
			e.add(path, "no run %s", s.Run)
		}
	}
}
