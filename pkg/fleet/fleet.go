// Package fleet reads cluster files: Clusters, the MachinePools and Machines that belong to them,
// and the MachineConfigs they name.
//
// A Cluster names its flavor, its images, the config its nodes get and where its secrets are. A
// pool names the image, the config and the nodes of part of a cluster. Config comes from
// MachineConfigs, listed in configs, and from config files, listed in files.
//
// Load reads a file or a folder of files. Their paths are relative to the file that declares them,
// and file lists allow globs. Documents.Cluster returns one cluster to work on. Read takes
// documents that are already parsed, such as the chalkos controller's objects, which can only name
// MachineConfigs.
package fleet

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
)

const (
	// APIVersion is the API version of cluster files.
	APIVersion = apiGroup + "/v1alpha1"
	// DefaultFile is the file chalkctl reads in the current directory when neither --file nor a
	// context names cluster files.
	DefaultFile = "chalkos.yaml"
)

// apiGroup is the API group of cluster documents.
const apiGroup = "fleet.chalkos.dev"

// The kinds chalkctl reads.
const (
	KindCluster       = "Cluster"
	KindMachinePool   = "MachinePool"
	KindMachine       = "Machine"
	KindMachineConfig = "MachineConfig"
)

// controllerKinds are kinds of cluster files that only the chalkos controller reads.
var controllerKinds = []string{
	"ProvisionClass", "Provision", "Endpoint", "Operation", "CronOperation", "OperationPolicy",
}

// Metadata is a document's metadata.
type Metadata struct {
	Name string `json:"name"`
}

// Document is a cluster document as it is written in a file.
type Document[S any] struct {
	APIVersion string   `json:"apiVersion"`
	Kind       string   `json:"kind"`
	Metadata   Metadata `json:"metadata"`
	Spec       S        `json:"spec"`
}

// Ref refers to another document by name.
type Ref struct {
	Name string `json:"name"`
}

// Image is an image in a cluster's catalogue.
type Image struct {
	Source ImageSource `json:"source"`
}

// ImageSource is where an image comes from. Exactly one field is set: the directory of an image
// build, as nix build makes it, or the image's reference in an OCI registry.
type ImageSource struct {
	Directory string `json:"directory,omitempty"`
	// OCI is the image's reference with a tag or a digest, such as ghcr.io/example/node-metal:v1.
	OCI string `json:"oci,omitempty"`
}

// SecretsSource is where a cluster's secrets are. chalkctl reads only file.
type SecretsSource struct {
	File      *SecretsFile   `json:"file,omitempty"`
	SecretRef *Ref           `json:"secretRef,omitempty"`
	OpenBao   map[string]any `json:"openbao,omitempty"`
}

// SecretsFile is an age or SOPS secrets file. Its path is relative to the Cluster document.
type SecretsFile struct {
	Path string `json:"path"`
}

// BootstrapClient is a client certificate of a Bootstrap CA, with its key. It is used to install
// the cluster's machines in maintenance mode when their image carries that CA. Exactly one field is
// set: a file, which chalkctl reads, or a kubernetes.io/tls Secret, which the chalkos controller
// reads.
type BootstrapClient struct {
	File      *BootstrapClientFile `json:"file,omitempty"`
	SecretRef *Ref                 `json:"secretRef,omitempty"`
}

// BootstrapClientFile is a PEM file with a client certificate and its key. Its path is relative to
// the Cluster document.
type BootstrapClientFile struct {
	Path string `json:"path"`
}

// RotationPolicy says whether the controller rotates a cluster's CAs and materials when they enter
// their renewal window.
type RotationPolicy struct {
	Auto bool `json:"auto"`
}

// Rollout holds a cluster's defaults for runs. A pool can narrow them.
type Rollout struct {
	MaxUnavailable  int    `json:"maxUnavailable,omitempty"`
	StopOnFailure   *bool  `json:"stopOnFailure,omitempty"`
	Trial           string `json:"trial,omitempty"`
	AllowDisruption bool   `json:"allowDisruption,omitempty"`
}

// ClusterSpec is a Cluster's spec.
type ClusterSpec struct {
	// Flavor is the flavor every image of the cluster carries; empty for plain images.
	Flavor string `json:"flavor,omitempty"`
	// Images are the cluster's images by name. A pool selects one with imageName.
	Images map[string]Image `json:"images,omitempty"`
	// Configs are the MachineConfigs every node gets first. Files are the config files it gets
	// next, with their paths resolved.
	Configs []Ref          `json:"configs,omitempty"`
	Files   []string       `json:"files,omitempty"`
	Secrets *SecretsSource `json:"secrets,omitempty"`
	// BootstrapClients are the certificates an install can present to a machine whose image carries
	// a Bootstrap CA. It presents the first one that CA issued.
	BootstrapClients []BootstrapClient `json:"bootstrapClients,omitempty"`
	Rollout          *Rollout          `json:"rollout,omitempty"`
	RotationPolicy   *RotationPolicy   `json:"rotationPolicy,omitempty"`
}

// PoolSpec is a MachinePool's spec.
type PoolSpec struct {
	ClusterRef Ref      `json:"clusterRef"`
	ImageName  string   `json:"imageName"`
	Configs    []Ref    `json:"configs,omitempty"`
	Files      []string `json:"files,omitempty"`
	Rollout    *Rollout `json:"rollout,omitempty"`
	// Architecture is the default for the pool's machines that do not set their own.
	Architecture string `json:"architecture,omitempty"`
	// NodeTemplate holds documents rendered for each machine of the pool. ${} contains CEL that
	// reads machine.
	NodeTemplate []map[string]any   `json:"nodeTemplate,omitempty"`
	Machines     map[string]Machine `json:"machines,omitempty"`
}

// Machine is a machine of a pool: its address, its own config, the values its pool's nodeTemplate
// reads, and whether runs over the whole cluster skip it.
type Machine struct {
	Address string         `json:"address,omitempty"`
	Configs []Ref          `json:"configs,omitempty"`
	Files   []string       `json:"files,omitempty"`
	Facts   map[string]any `json:"facts,omitempty"`
	Locked  bool           `json:"locked,omitempty"`
	// Architecture is the machine's architecture, such as arm64. Cluster.Architecture gives the
	// one that applies when it is empty.
	Architecture string `json:"architecture,omitempty"`
}

// MachineSpec is the spec of a standalone Machine document. It adds the machine's cluster and pool.
type MachineSpec struct {
	ClusterRef Ref `json:"clusterRef"`
	PoolRef    Ref `json:"poolRef"`
	Machine
}

// MachineConfigSpec is a MachineConfig's spec: config documents, as in a config file.
type MachineConfigSpec struct {
	Documents []map[string]any `json:"documents"`
}

// MachineConfig is a MachineConfig from the documents. Its config documents apply wherever configs
// names it.
type MachineConfig struct {
	Name string
	// Path is the file that declares it. Relative sources of its Secret documents resolve against
	// that file's directory. For documents built by Read, it is what holds the MachineConfig, such
	// as "MachineConfig/lab-common".
	Path      string
	Documents []config.Document
	// label is how messages refer to it.
	label string
}

// Filter selects a node's documents from those of its files, for example for a flavor that gives
// some kinds only to some nodes. It returns docs or a new slice, and does not change any document.
type Filter func(docs []config.Document) []config.Document

// Documents are cluster files read together from one file or a folder: Clusters with their pools
// and machines. All paths are resolved and all references checked. A command builds one cluster
// from them.
type Documents struct {
	// Path is the absolute path of the file or folder Load read; empty for Read.
	Path     string
	clusters map[string]*Cluster
	// files are the absolute paths of the files Load read, in read order.
	files []string

	filters []Filter
	// fs resolves, lists and reads the config files the documents name. Unused with Read, whose
	// documents cannot name files.
	fs fileSource
	// configs maps the MachineConfigs of the documents by name.
	configs map[string]*MachineConfig
	// endpoints are the documents every node gets first, from Options.Endpoints.
	endpoints []config.Document
	// registry is Options.Registry, wrapped so that it is called only once.
	registry func() (ociimage.Reader, error)
	// sourcesOf is Options.Sources, which overrides the image sources from the documents.
	sourcesOf func(ref string) ([]ociimage.Source, error)
	// ctx is the context of the command that loaded the documents. Cancelling it ends their
	// registry reads.
	ctx context.Context
	// dir is the directory that paths in messages are relative to: Path itself if it is a
	// directory, else its parent.
	dir string
	// parsed caches the documents of each config file by path. parsedMu guards it because chalkctl
	// builds node configs concurrently.
	parsedMu sync.Mutex
	parsed   map[string][]config.Document
	// mu guards artifacts, which caches each OCI image by reference and architecture, or the error
	// from reading it.
	mu        sync.Mutex
	artifacts map[artifactKey]artifactRead
	// pinned maps each reference read so far to the digest it resolved to. A tag that moves during
	// a command must not give the architectures images of different releases.
	pinned map[string]string
	// display maps each file of the documents to its name in messages.
	display map[string]string
}

// Cluster is a Cluster from the documents with its pools, and with absolute paths. chalkctl's
// flavors see it as a flavor.Cluster.
type Cluster struct {
	name string
	// Path is the file that declares it.
	Path  string
	Spec  ClusterSpec
	Pools []*Pool
	docs  *Documents
}

// Pool is a MachinePool of a cluster with its machines, and with absolute paths.
type Pool struct {
	Name string
	// Path is the file that declares it.
	Path string
	Spec PoolSpec
	// declared maps each machine that has its own Machine document to that document's file. The
	// others are declared in the pool's Path.
	declared map[string]string
	// template is the pool's nodeTemplate with its expressions compiled; nil without one.
	template *nodeTemplate
}

// Name is the cluster's name. The fences on its nodes and its run files contain it.
func (c *Cluster) Name() string { return c.name }

// RotationPolicy returns the cluster's rotation policy. The default is automatic rotation.
func (c *Cluster) RotationPolicy() RotationPolicy {
	if p := c.Spec.RotationPolicy; p != nil {
		return *p
	}
	return RotationPolicy{Auto: true}
}

// Image returns the cluster's image with the given name, as used in a pool's imageName.
func (c *Cluster) Image(name string) (Image, error) {
	img, ok := c.Spec.Images[name]
	if !ok {
		return Image{}, fmt.Errorf("the images of Cluster %s define no %s", c.name, name)
	}
	return img, nil
}

// SecretsFile returns the absolute path from the Cluster's spec.secrets.file.path, or "" if it has
// none.
func (c *Cluster) SecretsFile() string {
	if s := c.Spec.Secrets; s != nil && s.File != nil {
		return s.File.Path
	}
	return ""
}

// BootstrapClientFiles returns the absolute paths of the files in spec.bootstrapClients, in order.
// It leaves out Secrets, which only the controller reads.
func (c *Cluster) BootstrapClientFiles() []string {
	var paths []string
	for _, b := range c.Spec.BootstrapClients {
		if b.File != nil {
			paths = append(paths, b.File.Path)
		}
	}
	return paths
}

// MachineConfig returns the documents' MachineConfig with the given name, or nil if there is none.
func (c *Cluster) MachineConfig(name string) *MachineConfig { return c.docs.configs[name] }

// MachineConfigs returns the MachineConfigs named in configs at any level of the cluster, in the
// order they are first named.
func (c *Cluster) MachineConfigs() []*MachineConfig {
	var out []*MachineConfig
	seen := map[string]bool{}
	add := func(refs []Ref) {
		for _, r := range refs {
			if mc := c.docs.configs[r.Name]; mc != nil && !seen[r.Name] {
				seen[r.Name] = true
				out = append(out, mc)
			}
		}
	}
	add(c.Spec.Configs)
	for _, p := range c.Pools {
		add(p.Spec.Configs)
		for _, n := range slices.Sorted(maps.Keys(p.Spec.Machines)) {
			add(p.Spec.Machines[n].Configs)
		}
	}
	return out
}

// Partial returns false, because cluster files contain every node's documents.
func (c *Cluster) Partial() bool { return false }

// NodeNames returns the names of the cluster's nodes, sorted.
func (c *Cluster) NodeNames() []string {
	var names []string
	for _, p := range c.Pools {
		names = append(names, slices.Collect(maps.Keys(p.Spec.Machines))...)
	}
	slices.Sort(names)
	return names
}

// Pool returns the pool that lists the node, or nil if the node is not in this cluster.
func (c *Cluster) Pool(node string) *Pool {
	for _, p := range c.Pools {
		if _, ok := p.Spec.Machines[node]; ok {
			return p
		}
	}
	return nil
}

// Declaration describes the document that declares the node, for messages: "MachinePool servers
// (chalkos.yaml)" for a machine listed in its pool, or "Machine node4 (machines.yaml)" for a
// machine with its own document. It is empty for a node the cluster does not have.
func (c *Cluster) Declaration(node string) string {
	p := c.Pool(node)
	if p == nil {
		return ""
	}
	if file, ok := p.declared[node]; ok {
		return fmt.Sprintf("%s %s (%s)", KindMachine, node, c.docs.Display(file))
	}
	return fmt.Sprintf("%s %s (%s)", KindMachinePool, p.Name, c.docs.Display(p.Path))
}

// DeclaredIn returns the file that declares the node: that of its Machine document, else its
// pool's. It is empty for a node the cluster does not have.
func (c *Cluster) DeclaredIn(node string) string {
	p := c.Pool(node)
	if p == nil {
		return ""
	}
	return cmp.Or(p.declared[node], p.Path)
}

// OwnDocument reports whether the node has its own Machine document instead of an entry in its
// pool's machines.
func (c *Cluster) OwnDocument(node string) bool {
	p := c.Pool(node)
	if p == nil {
		return false
	}
	_, ok := p.declared[node]
	return ok
}

// Architecture returns the node's architecture. It is set on the machine or on its pool, otherwise it
// is arch.Default. It selects the node's image if the image's reference is an index.
func (c *Cluster) Architecture(node string) string {
	p := c.Pool(node)
	if p == nil {
		return arch.Default
	}
	return cmp.Or(p.Spec.Machines[node].Architecture, p.Spec.Architecture, arch.Default)
}

// Architectures returns the architectures of the pool's machines, sorted. For a pool without machines
// it returns the pool's own.
func (p *Pool) Architectures() []string {
	var all []string
	for _, m := range p.Spec.Machines {
		all = append(all, cmp.Or(m.Architecture, p.Spec.Architecture, arch.Default))
	}
	if len(all) == 0 {
		all = append(all, cmp.Or(p.Spec.Architecture, arch.Default))
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// Rollout returns the node's rollout: the cluster's, narrowed by its pool's.
func (c *Cluster) Rollout(node string) Rollout {
	var r Rollout
	if c.Spec.Rollout != nil {
		r = *c.Spec.Rollout
	}
	p := c.Pool(node)
	if p == nil || p.Spec.Rollout == nil {
		return r
	}
	pr := *p.Spec.Rollout
	if pr.MaxUnavailable > 0 && (r.MaxUnavailable == 0 || pr.MaxUnavailable < r.MaxUnavailable) {
		r.MaxUnavailable = pr.MaxUnavailable
	}
	if pr.Trial != "" && (r.Trial == "" || shorter(pr.Trial, r.Trial)) {
		r.Trial = pr.Trial
	}
	// A pool that sets a rollout allows disruption only where its cluster does too.
	r.AllowDisruption = r.AllowDisruption && pr.AllowDisruption
	return r
}

// NodesRollout is the rollout that applies to a run over several nodes of a cluster.
type NodesRollout struct {
	// MaxUnavailable is the smallest maxUnavailable of the nodes' rollouts, or 1 if none sets it.
	MaxUnavailable int
	// Trial is the shortest trial of the nodes' rollouts, or 0 unless every node's rollout has one.
	Trial time.Duration
	// AllowDisruption is set when every node's rollout allows disruption.
	AllowDisruption bool
}

// RolloutOf returns the rollout of a run over the nodes. It takes each node's rollout, as Rollout
// returns it, and narrows them across the nodes. A node without a pool has no rollout: it does not
// limit maxUnavailable, but it rules out a trial and disruption.
func (c *Cluster) RolloutOf(nodes []string) NodesRollout {
	r := NodesRollout{AllowDisruption: len(nodes) > 0}
	trials := len(nodes) > 0
	for _, n := range nodes {
		if c.Pool(n) == nil {
			trials, r.AllowDisruption = false, false
			continue
		}
		ro := c.Rollout(n)
		if m := ro.MaxUnavailable; m > 0 && (r.MaxUnavailable == 0 || m < r.MaxUnavailable) {
			r.MaxUnavailable = m
		}
		// Build checked that a trial parses, so this only fails for a node without one.
		if d, err := time.ParseDuration(ro.Trial); err != nil || d <= 0 {
			trials = false
		} else if r.Trial == 0 || d < r.Trial {
			r.Trial = d
		}
		r.AllowDisruption = r.AllowDisruption && ro.AllowDisruption
	}
	if !trials {
		r.Trial = 0
	}
	r.MaxUnavailable = max(r.MaxUnavailable, 1)
	return r
}

// shorter reports whether duration a is shorter than b. Build checked that both parse.
func shorter(a, b string) bool {
	da, _ := time.ParseDuration(a)
	db, _ := time.ParseDuration(b)
	return da < db
}

// ClusterNames returns the names of the Clusters in the documents, sorted.
func (s *Documents) ClusterNames() []string { return slices.Sorted(maps.Keys(s.clusters)) }

// Cluster returns the Cluster with the given name, with its pools and machines.
func (s *Documents) Cluster(name string) (*Cluster, error) {
	if c, ok := s.clusters[name]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("the documents declare no Cluster %s (they have: %s)", name, strings.Join(s.ClusterNames(), ", "))
}

// NodeCluster returns the Cluster whose pools list the node.
func (s *Documents) NodeCluster(node string) (*Cluster, error) {
	for _, name := range s.ClusterNames() {
		if c := s.clusters[name]; c.Pool(node) != nil {
			return c, nil
		}
	}
	return nil, fmt.Errorf("no pool of the documents lists the node %s", node)
}

// Files returns the files Load read, in read order, named as in messages.
func (s *Documents) Files() []string {
	var out []string
	for _, f := range s.files {
		out = append(out, s.Display(f))
	}
	return out
}

// Display returns the name of a file of the documents for messages, based on the path the documents
// were loaded from.
func (s *Documents) Display(file string) string {
	if d, ok := s.display[file]; ok {
		return d
	}
	return s.rel(file)
}
