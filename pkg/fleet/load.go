package fleet

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// schemaFiles are the JSON Schemas of the kinds, which docgen documents as well.
//
//go:embed schemas/*.json
var schemaFiles embed.FS

// schemas compiles schemaFiles on first use.
var schemas = sync.OnceValues(func() (*schema.Schemas, error) {
	entries, err := schemaFiles.ReadDir("schemas")
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		data, err := schemaFiles.ReadFile(path.Join("schemas", e.Name()))
		if err != nil {
			return nil, err
		}
		files[e.Name()] = data
	}
	return schema.LoadFiles(files)
})

// Load reads cluster files from path. It is either one file with documents separated by ---, or a
// folder whose *.yaml and *.yml files are read, without its subfolders. A file may start with the
// guard. Load makes the same checks as Read. Paths and globs are relative to the file that contains
// them, and the config files listed in files are read from the file system. Each node's documents
// pass through opts.Filters in order.
func Load(ctx context.Context, path string, opts Options) (*Documents, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	files, dir, err := documentFiles(abs)
	if err != nil {
		return nil, err
	}
	s := newDocuments(ctx, opts)
	s.Path, s.dir, s.files, s.fs = abs, dir, files, fileSource{dir: dir}
	s.display[abs] = path
	var docs []Located
	for _, f := range files {
		s.display[f] = displayPath(path, abs, f)
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		data, _, err = StripGuard(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.display[f], err)
		}
		parsed, err := config.Parse(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.display[f], err)
		}
		for _, d := range parsed {
			docs = append(docs, Located{From: f, Doc: d})
		}
	}
	if err := s.build(docs); err != nil {
		return nil, err
	}
	return s, nil
}

// Located is a cluster document and its origin: a file's path in chalkctl, or an object such as
// "MachinePool/prod-workers" in the controller.
type Located struct {
	From string
	Doc  config.Document
}

// Options control how Load and Read read what the documents name.
type Options struct {
	// Filters are applied to each node's documents, in order.
	Filters []Filter
	// Endpoints are documents that every node of every cluster gets first, such as those from the
	// chalkos controller's Endpoint objects.
	Endpoints []config.Document
	// Registry returns the reader for images in registries. It is called once, at the first read,
	// so a caller can load its credentials then. If nil, the default keychain and the system's
	// roots are used, without a client certificate.
	Registry func() (ociimage.Reader, error)
	// Sources, when set, returns the sources of each image read from a registry. It replaces
	// Registry and the Mirror and Registry documents. It is for tools on the operator's machine,
	// such as chalklab, that read images according to their own flags instead of the way the
	// cluster's nodes pull them.
	Sources func(ref string) ([]ociimage.Source, error)
}

// Read checks cluster documents together, as Load does for files. Names must be unique, references
// must exist, and each pool's Cluster must define its image. Documents that only the chalkos
// controller reads, and documents that belong in a node's config, are refused.
//
// Read accepts what chalkctl reads. It therefore refuses the fields that only the controller reads,
// and the controller strips them first. It also refuses what only exists on a file system: config
// files, an image directory and a secrets file.
//
// MachineConfigs are passed among docs. Messages name each document by its origin. Images in
// registries are read under ctx.
func Read(ctx context.Context, docs []Located, opts Options) (*Documents, error) {
	for _, l := range docs {
		if err := filesOnly(l.Doc); err != nil {
			return nil, fmt.Errorf("%s: %w", l.From, err)
		}
	}
	s := newDocuments(ctx, opts)
	if err := s.build(docs); err != nil {
		return nil, err
	}
	return s, nil
}

// filesOnly refuses what a document can only name on a file system: config files, an image
// directory and a secrets file.
func filesOnly(d config.Document) error {
	spec, _ := d.Object["spec"].(map[string]any)
	if _, ok := spec["files"]; ok {
		return fmt.Errorf("%s %s: spec.files names config files, which chalkctl reads; the chalkos controller reads the MachineConfigs that configs names", d.Kind, d.Name)
	}
	machines, _ := spec["machines"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(machines)) {
		if m, _ := machines[name].(map[string]any); m["files"] != nil {
			return fmt.Errorf("%s %s: spec.machines.%s.files names config files, which chalkctl reads; the chalkos controller reads the MachineConfigs that configs names", d.Kind, d.Name, name)
		}
	}
	if d.Kind != KindCluster {
		return nil
	}
	images, _ := spec["images"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(images)) {
		im, _ := images[name].(map[string]any)
		src, _ := im["source"].(map[string]any)
		if _, ok := src["directory"]; ok {
			return fmt.Errorf("%s %s: the image %s names a directory as its source; the chalkos controller reads images from registries, so name its oci reference", d.Kind, d.Name, name)
		}
	}
	secrets, _ := spec["secrets"].(map[string]any)
	if _, ok := secrets["file"]; ok {
		return fmt.Errorf("%s %s: spec.secrets.file names a file; the chalkos controller reads secrets from secretRef", d.Kind, d.Name)
	}
	return nil
}

// newDocuments returns empty documents configured by opts.
func newDocuments(ctx context.Context, opts Options) *Documents {
	registry := opts.Registry
	if registry == nil {
		registry = func() (ociimage.Reader, error) { return ociimage.Reader{Keychain: authn.DefaultKeychain}, nil }
	}
	return &Documents{
		filters: opts.Filters, endpoints: opts.Endpoints, registry: sync.OnceValues(registry), sourcesOf: opts.Sources, ctx: ctx,
		parsed: map[string][]config.Document{}, display: map[string]string{}, configs: map[string]*MachineConfig{},
	}
}

// documentFiles returns the files at path: the file itself, or a folder's *.yaml and *.yml files in
// name order. Subfolders are skipped because they hold the config files that Clusters name. dir is
// the folder that paths in messages are relative to.
func documentFiles(path string) (files []string, dir string, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, "", err
	}
	if !info.IsDir() {
		return []string{path}, filepath.Dir(path), nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, "", err
	}
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); ext != ".yaml" && ext != ".yml" {
			continue
		}
		f := filepath.Join(path, e.Name())
		// Keep a file that cannot be inspected, such as a dangling link, so that reading it reports
		// the error.
		if info, err := os.Stat(f); err == nil && info.IsDir() {
			continue
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, "", fmt.Errorf("%s holds no *.yaml or *.yml file of cluster files", path)
	}
	return files, path, nil
}

// displayPath returns a file's name for messages: the path as given, or the file joined to the
// directory as given.
func displayPath(given, abs, file string) string {
	if file == abs {
		return given
	}
	return filepath.Join(given, filepath.Base(file))
}

// build checks docs and fills s from them.
func (s *Documents) build(docs []Located) error {
	sch, err := schemas()
	if err != nil {
		return err
	}
	var (
		clusters = map[string]*Cluster{}
		pools    = map[string]*Pool{}
		order    []*Pool
		// listed maps each machine to its pool.
		listed = map[string]*Pool{}
		// standalone holds the Machine documents. They are merged into their pools once every pool
		// is read.
		standalone []Located
	)
	for _, l := range docs {
		in := func(err error) error { return fmt.Errorf("%s: %w", s.Display(l.From), err) }
		if err := refuse(l.Doc); err != nil {
			return in(err)
		}
		if err := oneSource(l.Doc); err != nil {
			return in(err)
		}
		if err := sch.Validate(l.Doc.Object); err != nil {
			return in(err)
		}
		switch l.Doc.Kind {
		case KindCluster:
			var d Document[ClusterSpec]
			if err := decode(l.Doc, &d); err != nil {
				return in(err)
			}
			if other, ok := clusters[d.Metadata.Name]; ok {
				return fmt.Errorf("Cluster %s is declared twice: %s and %s", d.Metadata.Name, s.Display(other.Path), s.Display(l.From))
			}
			if err := checkRollout(d.Spec.Rollout); err != nil {
				return in(fmt.Errorf("Cluster %s: %w", d.Metadata.Name, err))
			}
			if err := s.cluster(l.From, &d.Spec); err != nil {
				return in(fmt.Errorf("Cluster %s: %w", d.Metadata.Name, err))
			}
			clusters[d.Metadata.Name] = &Cluster{name: d.Metadata.Name, Path: l.From, Spec: d.Spec, docs: s}
		case KindMachinePool:
			var d Document[PoolSpec]
			if err := decode(l.Doc, &d); err != nil {
				return in(err)
			}
			name := d.Metadata.Name
			if other, ok := pools[name]; ok {
				return fmt.Errorf("MachinePool %s is declared twice: %s and %s", name, s.Display(other.Path), s.Display(l.From))
			}
			if err := checkRollout(d.Spec.Rollout); err != nil {
				return in(fmt.Errorf("MachinePool %s: %w", name, err))
			}
			d.Spec.Files = s.resolve(l.From, d.Spec.Files)
			// Read the template and the facts from the parsed document, where numbers are exact.
			spec, _ := l.Doc.Object["spec"].(map[string]any)
			listedRaw, _ := spec["machines"].(map[string]any)
			machines := map[string]Machine{}
			for _, n := range slices.Sorted(maps.Keys(d.Spec.Machines)) {
				if other, ok := listed[n]; ok {
					return in(fmt.Errorf("MachinePool %s: %s is listed in MachinePool %s too (%s); a machine belongs to one pool", name, n, other.Name, s.Display(other.Path)))
				}
				m := d.Spec.Machines[n]
				m.Files = s.resolve(l.From, m.Files)
				raw, _ := listedRaw[n].(map[string]any)
				m.Facts = facts(raw["facts"])
				machines[n] = m
			}
			d.Spec.Machines = machines
			p := &Pool{Name: name, Path: l.From, Spec: d.Spec, declared: map[string]string{}}
			if raw, ok := spec["nodeTemplate"].([]any); ok {
				if p.template, err = compileTemplate(fmt.Sprintf("%s %s", KindMachinePool, name), raw); err != nil {
					return in(err)
				}
			}
			for n := range machines {
				listed[n] = p
			}
			pools[name] = p
			order = append(order, p)
		case KindMachine:
			standalone = append(standalone, l)
		case KindMachineConfig:
			mc, err := s.machineConfig(l)
			if err != nil {
				return in(err)
			}
			if other, ok := s.configs[mc.Name]; ok {
				return fmt.Errorf("MachineConfig %s is declared twice: %s and %s", mc.Name, s.Display(other.Path), s.Display(l.From))
			}
			s.configs[mc.Name] = mc
		}
	}
	for _, p := range order {
		in := func(err error) error {
			return fmt.Errorf("%s: MachinePool %s: %w", s.Display(p.Path), p.Name, err)
		}
		c, ok := clusters[p.Spec.ClusterRef.Name]
		if !ok {
			return in(fmt.Errorf("clusterRef names the cluster %s, which the documents do not declare", p.Spec.ClusterRef.Name))
		}
		if _, ok := c.Spec.Images[p.Spec.ImageName]; !ok {
			return in(fmt.Errorf("imageName names %s, which the images of Cluster %s do not define", p.Spec.ImageName, c.Name()))
		}
		c.Pools = append(c.Pools, p)
	}
	for _, l := range standalone {
		var d Document[MachineSpec]
		if err := decode(l.Doc, &d); err != nil {
			return fmt.Errorf("%s: %w", s.Display(l.From), err)
		}
		name := d.Metadata.Name
		in := func(err error) error { return fmt.Errorf("%s: Machine %s: %w", s.Display(l.From), name, err) }
		p, ok := pools[d.Spec.PoolRef.Name]
		if !ok {
			return in(fmt.Errorf("poolRef names the pool %s, which the documents do not declare", d.Spec.PoolRef.Name))
		}
		if _, ok := clusters[d.Spec.ClusterRef.Name]; !ok {
			return in(fmt.Errorf("clusterRef names the cluster %s, which the documents do not declare", d.Spec.ClusterRef.Name))
		}
		if d.Spec.ClusterRef.Name != p.Spec.ClusterRef.Name {
			return in(fmt.Errorf("clusterRef names the cluster %s, but its pool %s is of cluster %s", d.Spec.ClusterRef.Name, p.Name, p.Spec.ClusterRef.Name))
		}
		if other, ok := listed[name]; ok {
			return in(fmt.Errorf("%s is declared twice: here and in %s", name, s.Display(cmp.Or(other.declared[name], other.Path))))
		}
		m := d.Spec.Machine
		m.Files = s.resolve(l.From, m.Files)
		spec, _ := l.Doc.Object["spec"].(map[string]any)
		m.Facts = facts(spec["facts"])
		p.Spec.Machines[name] = m
		p.declared[name] = l.From
		listed[name] = p
	}
	for _, c := range clusters {
		slices.SortFunc(c.Pools, func(a, b *Pool) int { return strings.Compare(a.Name, b.Name) })
	}
	if err := s.checkConfigs(clusters); err != nil {
		return err
	}
	s.clusters = clusters
	return nil
}

// machineConfig reads a MachineConfig document. None of the documents in it may be a cluster
// document.
func (s *Documents) machineConfig(l Located) (*MachineConfig, error) {
	var d Document[MachineConfigSpec]
	if err := decode(l.Doc, &d); err != nil {
		return nil, err
	}
	mc := &MachineConfig{Name: d.Metadata.Name, Path: l.From, label: l.From}
	if s.Path != "" {
		mc.label = fmt.Sprintf("%s %s (%s)", KindMachineConfig, mc.Name, s.Display(l.From))
	}
	// Read the documents from the parsed document, where numbers are exact.
	spec, _ := l.Doc.Object["spec"].(map[string]any)
	items, _ := spec["documents"].([]any)
	for i, item := range items {
		obj, _ := item.(map[string]any)
		doc := config.FromObject(schema.DeepCopy(obj).(map[string]any))
		if group, _, _ := strings.Cut(doc.APIVersion, "/"); group == apiGroup {
			return nil, fmt.Errorf("%s %s: documents[%d] is a %s, a cluster document; declare it at the top level", KindMachineConfig, mc.Name, i, doc.Kind)
		}
		mc.Documents = append(mc.Documents, doc)
	}
	return mc, nil
}

// checkConfigs checks that every MachineConfig named in the configs of a Cluster, pool or machine
// exists.
func (s *Documents) checkConfigs(clusters map[string]*Cluster) error {
	missing := "which the cluster files do not declare"
	if s.Path == "" {
		missing = "which does not exist"
	}
	check := func(where string, field string, refs []Ref) error {
		for i, r := range refs {
			if _, ok := s.configs[r.Name]; !ok {
				return fmt.Errorf("%s: %s[%d] names the MachineConfig %s, %s", where, field, i, r.Name, missing)
			}
		}
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(clusters)) {
		c := clusters[name]
		if err := check(fmt.Sprintf("%s: %s %s", s.Display(c.Path), KindCluster, name), "configs", c.Spec.Configs); err != nil {
			return err
		}
		for _, p := range c.Pools {
			if err := check(fmt.Sprintf("%s: %s %s", s.Display(p.Path), KindMachinePool, p.Name), "configs", p.Spec.Configs); err != nil {
				return err
			}
			for _, n := range slices.Sorted(maps.Keys(p.Spec.Machines)) {
				where, field := fmt.Sprintf("%s: %s %s", s.Display(p.Path), KindMachinePool, p.Name), "machines."+n+".configs"
				if file, ok := p.declared[n]; ok {
					where, field = fmt.Sprintf("%s: %s %s", s.Display(file), KindMachine, n), "configs"
				}
				if err := check(where, field, p.Spec.Machines[n].Configs); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// cluster checks a Cluster's images and makes its paths absolute. The file system resolves its
// files. The image directories, the secrets file and the bootstrap clients' files are resolved
// against the directory of from.
func (s *Documents) cluster(from string, spec *ClusterSpec) error {
	dir := filepath.Dir(from)
	images := map[string]Image{}
	// Sorted, so that several bad references always give the same first error.
	for _, name := range slices.Sorted(maps.Keys(spec.Images)) {
		src := spec.Images[name].Source
		if src.OCI != "" {
			if _, err := ociimage.ParseReference(src.OCI); err != nil {
				return fmt.Errorf("the image %s: %w", name, err)
			}
		}
		images[name] = Image{Source: ImageSource{Directory: absolute(dir, src.Directory), OCI: src.OCI}}
	}
	spec.Images = images
	spec.Files = s.resolve(from, spec.Files)
	if sec := spec.Secrets; sec != nil && sec.File != nil {
		sec.File.Path = absolute(dir, sec.File.Path)
	}
	for _, b := range spec.BootstrapClients {
		if b.File != nil {
			b.File.Path = absolute(dir, b.File.Path)
		}
	}
	return nil
}

// facts returns a machine's facts as parsed, for its pool's nodeTemplate; nil without facts.
// Integers become int64 and other numbers float64, so that CEL sees 2 as an integer.
func facts(raw any) map[string]any {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	return schema.MapJSON(m, func(x any) any {
		n, ok := x.(json.Number)
		if !ok {
			return x
		}
		if i, err := strconv.ParseInt(string(config.Integral(n).(json.Number)), 10, 64); err == nil {
			return i
		}
		f, _ := n.Float64()
		return f
	}).(map[string]any)
}

// decode reads a document into d.
func decode(doc config.Document, d any) error {
	raw, err := json.Marshal(doc.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, d)
}

// checkRollout refuses a trial that is not a duration, and a rollout that would continue after a
// failure.
func checkRollout(r *Rollout) error {
	if r == nil {
		return nil
	}
	if r.Trial != "" {
		if _, err := time.ParseDuration(r.Trial); err != nil {
			return fmt.Errorf("rollout.trial %q is no duration, such as 10m", r.Trial)
		}
	}
	if r.StopOnFailure != nil && !*r.StopOnFailure {
		return fmt.Errorf("rollout.stopOnFailure: chalkctl stops a run at its first failure, so false is refused")
	}
	return nil
}

// refuse refuses a document chalkctl does not read. It may belong to another API and so not be a
// cluster document, or its kind or one of its fields is only for the chalkos controller.
func refuse(d config.Document) error {
	const read = "chalkctl reads Cluster, MachinePool, Machine and MachineConfig documents"
	switch {
	case d.APIVersion != APIVersion && strings.HasPrefix(d.APIVersion, apiGroup+"/"):
		return fmt.Errorf("%s of %s: chalkctl reads %s", d, d.APIVersion, APIVersion)
	case d.APIVersion != APIVersion:
		return fmt.Errorf("%s of %s is a config document; reference it from files", d, d.APIVersion)
	case slices.Contains(controllerKinds, d.Kind):
		return fmt.Errorf("%s is read by the chalkos controller; %s", d, read)
	}
	spec, _ := d.Object["spec"].(map[string]any)
	for _, field := range []string{"paused", "management"} {
		if _, ok := spec[field]; ok {
			return fmt.Errorf("%s %s: spec.%s is read by the chalkos controller; chalkctl refuses it", d.Kind, d.Name, field)
		}
	}
	if err := machineConfigRefs(d, "spec.", spec); err != nil {
		return err
	}
	machines, _ := spec["machines"].(map[string]any)
	for _, n := range slices.Sorted(maps.Keys(machines)) {
		if m, ok := machines[n].(map[string]any); ok {
			if err := machineConfigRefs(d, "spec.machines."+n+".", m); err != nil {
				return err
			}
		}
	}
	return nil
}

// machineConfigRefs refuses a files entry of m that names a MachineConfig. The chalkos controller's
// objects did that before configs existed.
func machineConfigRefs(d config.Document, prefix string, m map[string]any) error {
	files, _ := m["files"].([]any)
	for i, f := range files {
		entry, _ := f.(map[string]any)
		ref, _ := entry["machineConfigRef"].(map[string]any)
		if entry != nil && entry["machineConfigRef"] != nil {
			name, _ := ref["name"].(string)
			return fmt.Errorf("%s %s: %sfiles[%d] names a MachineConfig; name it in configs: [{name: %s}]", d.Kind, d.Name, prefix, i, name)
		}
	}
	return nil
}

// oneSource refuses an image of a Cluster that has both a directory and an OCI reference as its
// source. The schema's oneOf would refuse it too, but with a less clear message.
func oneSource(d config.Document) error {
	if d.Kind != KindCluster {
		return nil
	}
	spec, _ := d.Object["spec"].(map[string]any)
	images, _ := spec["images"].(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(images)) {
		im, _ := images[name].(map[string]any)
		src, _ := im["source"].(map[string]any)
		_, dir := src["directory"]
		_, oci := src["oci"]
		if dir && oci {
			return fmt.Errorf("the image %s names both directory and oci as its source; name exactly one", name)
		}
	}
	return nil
}

// absolute resolves a path in the cluster files against the directory of the file that contains it.
// An empty path stays empty.
func absolute(dir, p string) string {
	switch {
	case p == "":
		return ""
	case filepath.IsAbs(p):
		return filepath.Clean(p)
	}
	return filepath.Join(dir, p)
}

// resolve resolves the paths and globs in the document from with the file system.
func (s *Documents) resolve(from string, patterns []string) []string {
	var out []string
	for _, p := range patterns {
		out = append(out, s.fs.Resolve(from, p))
	}
	return out
}

// escapeGlob escapes the characters that have a special meaning for filepath.Match.
func escapeGlob(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(`*?[\`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
