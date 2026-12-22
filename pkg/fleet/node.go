package fleet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// NodeConfig is a node's config, built from the cluster files.
type NodeConfig struct {
	// Name is the node's name, as in its node certificate.
	Name string
	// Cluster and Pool are the names of the node's cluster and of the pool that lists it.
	Cluster, Pool string
	// Documents are the node's documents in order, after the filters.
	Documents []config.Document
	// ImageName is the name of the pool's image. Depending on the image's source, either ImageDir
	// is its absolute directory or ImageOCI is its reference in a registry.
	ImageName, ImageDir, ImageOCI string
	// Architecture is the node's architecture, as returned by Cluster.Architecture.
	Architecture string
	// Image is the image's metadata.json, from its directory or its contract layer. It is set once
	// Resolve has read it. It stays on the operator's machine, and the documents chalkctl delivers
	// contain no root hash.
	Image *schema.Metadata
	// documentPaths maps each document to its file: a config file, or the file that declares its
	// MachineConfig or its pool's nodeTemplate.
	documentPaths map[config.ID]string
	// docs are the documents the config was built from. They cache images read from registries.
	docs *Documents
}

// readTimeout limits each read of an image in a registry. Without it, a registry that accepts a
// connection and never answers would hang the command.
var readTimeout = 2 * time.Minute

// artifactKey identifies an OCI image. The architecture is needed because an index has a different
// image for each.
type artifactKey struct{ ref, architecture string }

// artifactRead is the result of Documents.artifact for one OCI image: the image or the error.
type artifactRead struct {
	artifact *ociimage.Artifact
	err      error
}

// level is what a node gets from its cluster, its pool or itself: MachineConfigs, then config
// files.
type level struct {
	configs []Ref
	files   []string
}

// levels returns what the node gets from its cluster, its pool and itself, in that order.
func (c *Cluster) levels(p *Pool, node string) []level {
	m := p.Spec.Machines[node]
	return []level{{c.Spec.Configs, c.Spec.Files}, {p.Spec.Configs, p.Spec.Files}, {m.Configs, m.Files}}
}

// Files returns the config files of a node in order: its cluster's, its pool's, then its own. Each
// path or glob must match a file. Files matched by a glob are in name order. A file named twice
// keeps its first position. Errors name the node.
func (c *Cluster) Files(node string) ([]string, error) {
	p := c.Pool(node)
	if p == nil {
		return nil, c.noNode(node)
	}
	var patterns []string
	for _, l := range c.levels(p, node) {
		patterns = append(patterns, l.files...)
	}
	files, err := c.docs.fs.Expand(patterns)
	if err != nil {
		return nil, fmt.Errorf("node %s: %w", node, err)
	}
	return files, nil
}

// Expand returns the config files that the resolved paths and globs match, as Files does for a
// node. Each pattern must match at least one file. Each file is listed once, in the order first
// named.
func (c *Cluster) Expand(patterns []string) ([]string, error) { return c.docs.fs.Expand(patterns) }

// ReadConfig parses a config file listed by Expand and caches the result until the documents are
// loaded again. The caller must not change the documents it returns.
func (c *Cluster) ReadConfig(file string) ([]config.Document, error) { return c.docs.read(file) }

// Node builds a node's config from these documents, in order:
//
//   - the documents of Options.Endpoints;
//   - those of its cluster, its pool and itself in turn, at each level first the MachineConfigs in
//     configs and then the config files;
//   - its pool's nodeTemplate, rendered for the node.
//
// A MachineConfig or file named twice keeps its first position. No two documents may share a kind
// and a name. The documents then pass through the filters. The node also gets its pool's image.
func (c *Cluster) Node(name string) (*NodeConfig, error) {
	p := c.Pool(name)
	if p == nil {
		return nil, c.noNode(name)
	}
	s := c.docs
	var docs []config.Document
	paths := map[config.ID]string{}
	labels := map[config.ID]string{}
	add := func(read []config.Document, path, label string) error {
		for _, d := range read {
			// The parsed source is shared by every node that gets it. Copy it, so that changing one
			// node's documents does not change another's.
			d.Object = schema.DeepCopy(d.Object).(map[string]any)
			if other, ok := labels[d.ID()]; ok {
				return fmt.Errorf("node %s: %s and %s both hold %s", name, other, label, d)
			}
			paths[d.ID()], labels[d.ID()] = path, label
			docs = append(docs, d)
		}
		return nil
	}
	if err := add(s.endpoints, "", "the cluster's Endpoint objects"); err != nil {
		return nil, err
	}
	configs, files := map[string]bool{}, map[string]bool{}
	for _, l := range c.levels(p, name) {
		for _, r := range l.configs {
			if configs[r.Name] {
				continue
			}
			configs[r.Name] = true
			mc := s.configs[r.Name]
			if err := add(mc.Documents, mc.Path, mc.label); err != nil {
				return nil, err
			}
		}
		expanded, err := s.fs.Expand(l.files)
		if err != nil {
			return nil, fmt.Errorf("node %s: %w", name, err)
		}
		for _, f := range expanded {
			if files[f] {
				continue
			}
			files[f] = true
			read, err := s.read(f)
			if err != nil {
				return nil, fmt.Errorf("node %s: %w", name, err)
			}
			if err := add(read, f, s.rel(f)); err != nil {
				return nil, err
			}
		}
	}
	if p.template != nil {
		rendered, err := p.template.render(machineObject(name, p))
		if err != nil {
			return nil, fmt.Errorf("node %s: %s %s: %w", name, KindMachinePool, p.Name, err)
		}
		if err := add(rendered, p.Path, fmt.Sprintf("the nodeTemplate of %s %s", KindMachinePool, p.Name)); err != nil {
			return nil, err
		}
	}
	source := c.Spec.Images[p.Spec.ImageName].Source
	nc := &NodeConfig{
		Name: name, Cluster: c.name, Pool: p.Name, ImageName: p.Spec.ImageName,
		ImageDir: source.Directory, ImageOCI: source.OCI, Architecture: c.Architecture(name), docs: s, documentPaths: paths,
	}
	for _, filter := range s.filters {
		docs = filter(docs)
	}
	nc.Documents = docs
	return nc, nil
}

// machineObject returns the machine as the object that a nodeTemplate reads, whether it is listed
// in its pool or has a Machine document.
func machineObject(name string, p *Pool) map[string]any {
	m := p.Spec.Machines[name]
	facts := m.Facts
	if facts == nil {
		facts = map[string]any{}
	}
	return map[string]any{
		"metadata": map[string]any{"name": name},
		"spec": map[string]any{
			"poolRef": map[string]any{"name": p.Name},
			"address": m.Address,
			"facts":   facts,
			"locked":  m.Locked,
		},
	}
}

// Documents returns the node's documents, as Node builds them.
func (c *Cluster) Documents(node string) ([]config.Document, error) {
	nc, err := c.Node(node)
	if err != nil {
		return nil, err
	}
	return nc.Documents, nil
}

// noNode returns the error for a node the cluster does not have.
func (c *Cluster) noNode(node string) error {
	return fmt.Errorf("the cluster %s of %s has no node %s; its nodes are %s", c.name, c.docs.Display(c.Path), node, strings.Join(c.NodeNames(), ", "))
}

// DocumentPath returns the file a document of the node comes from. This is its config file, or the
// file that declares its MachineConfig or its pool. Relative sources of a Secret document resolve
// against that file's directory. For documents built by Read, it is what holds the MachineConfig.
// It is empty for a document from Options.Endpoints.
func (c *NodeConfig) DocumentPath(id config.ID) string { return c.documentPaths[id] }

// StaticAddresses returns the node's static addresses from its Network documents.
func (c *NodeConfig) StaticAddresses() []string { return config.StaticAddresses(c.Documents) }

// Artifact returns the node's image from a registry. The image is read once per load of the
// documents, using the RegistrySources of the first node that reads it.
func (c *NodeConfig) Artifact() (*ociimage.Artifact, error) {
	if c.ImageOCI == "" || c.docs == nil {
		return nil, fmt.Errorf("the image %s of node %s comes from no registry", c.ImageName, c.Name)
	}
	a, err := c.docs.artifact(artifactKey{c.ImageOCI, c.Architecture}, c.Documents)
	if err != nil {
		return nil, fmt.Errorf("the image %s of node %s: %w", c.ImageName, c.Name, err)
	}
	return a, nil
}

// RegistrySources returns the sources of ref for the node. They come from the Mirror and Registry
// documents in its own config, and use the documents' Registry reader.
func (c *NodeConfig) RegistrySources(ref string) ([]ociimage.Source, error) {
	return c.docs.sources(ref, c.Documents)
}

// Resolve reads the metadata.json of the node's image once, from its directory or registry. It does
// not change the node's documents, so the config's version stays the same when the image is
// rebuilt.
func (c *NodeConfig) Resolve() (schema.Metadata, error) {
	if c.Image != nil {
		return *c.Image, nil
	}
	if c.ImageOCI != "" {
		a, err := c.Artifact()
		if err != nil {
			return schema.Metadata{}, err
		}
		// Read has already checked its root hash and platform against the image's header.
		md := a.Metadata
		c.Image = &md
		return md, nil
	}
	file := filepath.Join(c.ImageDir, "metadata.json")
	md, err := schema.ReadMetadata(c.ImageDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %s has no metadata.json; build the image or link its directory there", c.ImageName, c.Name, c.ImageDir)
	case err != nil:
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %w", c.ImageName, c.Name, err)
	}
	switch {
	case md.RootHash == "":
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %s names no root hash", c.ImageName, c.Name, file)
	case !schema.IsRootHash(md.RootHash):
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %s names the root hash %q, which is not 64 lower-case hex digits", c.ImageName, c.Name, file, md.RootHash)
	case md.Name == "":
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %s names no image name; it is no node image", c.ImageName, c.Name, file)
	case md.Platform == "":
		return schema.Metadata{}, fmt.Errorf("the image %s of node %s: %s names no platform", c.ImageName, c.Name, file)
	}
	c.Image = &md
	return md, nil
}

// artifact reads the OCI image for key once per load of the documents, and so once per command. It
// uses the Mirror and Registry documents in docs. Later calls return the first call's result,
// whatever docs they pass. The read uses the context the documents were read with and takes at most
// readTimeout.
func (s *Documents) artifact(key artifactKey, docs []config.Document) (*ociimage.Artifact, error) {
	ref := key.ref
	// Holding the lock during the read makes reads of different references wait for each other.
	// That is acceptable: a cluster has few images, and every node waits for its image anyway.
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.artifacts[key]; ok {
		return r.artifact, r.err
	}
	parent := s.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, readTimeout)
	defer cancel()
	from := cmp.Or(s.pinned[ref], ref)
	sources, err := s.sources(from, docs)
	var a *ociimage.Artifact
	if err == nil {
		a, err = ociimage.ReadFor(ctx, from, key.architecture, sources)
	}
	if err == nil && s.pinned[ref] == "" {
		if s.pinned == nil {
			s.pinned = map[string]string{}
		}
		s.pinned[ref] = cmp.Or(a.Index, a.Reference)
	}
	if err != nil && parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("the registry of %s did not answer within %s: %w", ref, readTimeout, err)
	}
	if err != nil {
		if _, rerr := s.reader(); rerr != nil {
			err = fmt.Errorf("%w (the credentials for registries did not load: %v)", err, rerr)
		}
	}
	if s.artifacts == nil {
		s.artifacts = map[artifactKey]artifactRead{}
	}
	s.artifacts[key] = artifactRead{a, err}
	return a, err
}

// reader returns the reader for images in registries, from Options.Registry. If that failed, it
// returns a reader with only the default keychain, and readerErr says why.
func (s *Documents) reader() (r ociimage.Reader, readerErr error) {
	if s.registry != nil {
		if r, readerErr = s.registry(); readerErr == nil {
			return r, nil
		}
	}
	return ociimage.Reader{Keychain: authn.DefaultKeychain}, readerErr
}

// sources returns the sources of ref: those from Options.Sources if set, else those from the Mirror
// and Registry documents in docs, with the documents' reader.
func (s *Documents) sources(ref string, docs []config.Document) ([]ociimage.Source, error) {
	if s.sourcesOf != nil {
		return s.sourcesOf(ref)
	}
	regs, err := config.RegistriesOf(docs, nil)
	if err != nil {
		return nil, err
	}
	r, _ := s.reader()
	return ociimage.RegistrySources(ref, regs, r)
}

// Artifact returns the OCI image at ref, which is read once per load of the cluster's documents,
// like NodeConfig.Artifact. It uses the Mirror and Registry documents of the first node, by name,
// that runs the image. If no node does, it reads directly from the registry. From an index it reads
// the image for that node's architecture, or for arch.Default if there is no such node.
func (c *Cluster) Artifact(ref string) (*ociimage.Artifact, error) {
	return c.ArtifactFor(ref, c.ImageArchitecture(ref))
}

// ArtifactFor is Artifact for a given architecture. It uses the documents of the first node of that
// architecture that runs the image.
func (c *Cluster) ArtifactFor(ref, architecture string) (*ociimage.Artifact, error) {
	var docs []config.Document
	if nc := c.nodeOf(ref, architecture); nc != nil {
		docs = nc.Documents
	}
	return c.docs.artifact(artifactKey{ref, architecture}, docs)
}

// ImageArchitecture is the architecture for which Artifact reads the image ref names.
func (c *Cluster) ImageArchitecture(ref string) string {
	if nc := c.nodeOf(ref, ""); nc != nil {
		return nc.Architecture
	}
	return arch.Default
}

// nodeOf returns the first node, by name, that runs the OCI image at ref and has the architecture. An
// empty architecture matches every node. It returns nil if there is no such node.
func (c *Cluster) nodeOf(ref, architecture string) *NodeConfig {
	for _, name := range c.NodeNames() {
		p := c.Pool(name)
		if c.Spec.Images[p.Spec.ImageName].Source.OCI != ref || architecture != "" && c.Architecture(name) != architecture {
			continue
		}
		// Skip a node whose config does not build; the next one may.
		if nc, err := c.Node(name); err == nil {
			return nc
		}
	}
	return nil
}

// read parses a config file of the documents and caches the result. Nodes that read it concurrently
// may each parse it.
func (s *Documents) read(file string) ([]config.Document, error) {
	s.parsedMu.Lock()
	docs, ok := s.parsed[file]
	s.parsedMu.Unlock()
	if ok {
		return docs, nil
	}
	docs, err := s.fs.Read(file)
	if err != nil {
		return nil, err
	}
	s.parsedMu.Lock()
	s.parsed[file] = docs
	s.parsedMu.Unlock()
	return docs, nil
}

// rel returns a path or glob for messages. It is relative to the directory of the cluster files if
// it is below it.
func (s *Documents) rel(p string) string { return rel(s.dir, p) }
