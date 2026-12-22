// Package schema reads the config contract of a chalkos image: metadata.json and a schemas
// directory with one JSON Schema per kind.
//
// A running node has only /etc/chalkos/schemas. It has no metadata.json, because that contains the
// root hash of the image itself. Each schema therefore describes its own kind in "x-chalkos-kind".
package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// metadataVersion is the version of metadata.json that this package reads.
const metadataVersion = 0

// Metadata is the metadata.json of an image directory.
type Metadata struct {
	SchemaVersion int    `json:"schemaVersion"`
	ID            string `json:"id"`
	// Revision and Tag are the git revision and tag given to mkImage. They are empty if none were
	// given. They are only informational.
	Revision string `json:"revision"`
	Tag      string `json:"tag"`
	// Name is the image's name, the same as CHALKOS_IMAGE in its os-release.
	Name string `json:"name"`
	// Platform is the platform the image is built for, such as metal or kvm.
	Platform string `json:"platform"`
	// Flavor is the image's flavor from chalkos.flavor. It is empty for a plain image.
	Flavor string `json:"flavor,omitempty"`
	// RootHash is the dm-verity root hash of the store in hex. It identifies the image's content.
	RootHash string `json:"rootHash"`
	// BootstrapCA has the image's bootstrap CA certificates in PEM. In maintenance mode chalkd
	// accepts client certificates from these CAs. If it is empty, the image accepts any client
	// until it is installed.
	BootstrapCA string `json:"bootstrapCA,omitempty"`
	// Annotations are the annotations of the image's OCI manifest, from
	// chalkos.imageDirectory.annotations. Examples are the git revision and tag and the flavor's
	// version.
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Kind is a config kind an image accepts.
type Kind struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// Multiple is true if a node's config may have more than one document of the kind.
	Multiple bool `json:"multiple"`
	// Withheld is true if the node keeps the kind's documents out of the world-readable config.
	// Only units granted the kind get them, as credentials. Renderers and validators do not get
	// them, but effects can react to their changes. A flavor sets this for a kind whose documents
	// contain secrets. It is required for every kind that embeds objects.
	Withheld bool `json:"withheld,omitempty"`
}

// rootHash matches the dm-verity root hash of a store as written in metadata.json and in an image's
// header.
var rootHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// IsRootHash reports whether s is a dm-verity root hash as written in metadata.json: 64 lower-case
// hex digits.
func IsRootHash(s string) bool { return rootHash.MatchString(s) }

// Schemas has the compiled schema of every kind in a set of schema files. It reads the kinds from
// "x-chalkos-kind" in each file and does not need metadata.json.
type Schemas struct {
	// kinds is in the order of the file names.
	kinds   []Kind
	schemas map[Kind]*jsonschema.Schema
	// files has the content of the schema files by name.
	files map[string][]byte
}

// LoadSchemas compiles every *.json file in dir. It skips directories and follows links. Errors
// include the path of the file.
func LoadSchemas(dir string) (*Schemas, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		files[e.Name()] = data
	}
	return compile(files, dir)
}

// compile compiles schema files, given by name, and builds the list of kinds from their
// "x-chalkos-kind". Each file must have the name that FileName returns for its kind, and each kind
// may appear once. Errors include the path of the file below dir, or only its name if dir is empty.
func compile(files map[string][]byte, dir string) (*Schemas, error) {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(noLoader{})
	// In draft 2020-12 "format" is only an annotation by default. The kinds' schemas need it to be
	// checked.
	c.AssertFormat()
	for _, f := range formats {
		c.RegisterFormat(f)
	}
	// In draft 2020-12 a vocabulary is only used if the metaschema lists it. The kinds' schemas use
	// the standard metaschema, which does not list this one.
	roots := map[uintptr]bool{}
	c.RegisterVocabulary(vocabulary(roots))
	c.AssertVocabs()
	ss := &Schemas{schemas: map[Kind]*jsonschema.Schema{}, files: files}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		path := filepath.Join(dir, name)
		doc, err := decodeDoc(files[name], path)
		if err != nil {
			return nil, err
		}
		k, kindRules, err := kindOf(doc, path)
		if err != nil {
			return nil, err
		}
		if _, dup := ss.schemas[key(k.APIVersion, k.Kind)]; dup {
			return nil, fmt.Errorf("%s: duplicate kind %s %s", path, k.APIVersion, k.Kind)
		}
		if want := FileName(k); want != name {
			return nil, fmt.Errorf("%s: should be named %s for its kind %s %s", path, want, k.APIVersion, k.Kind)
		}
		roots[mapID(doc.(map[string]any))] = true
		s, err := compileSchema(c, doc, path, name)
		if err != nil {
			return nil, fmt.Errorf("schema of %s %s: %w", k.APIVersion, k.Kind, err)
		}
		extOf(s).ann.KindRules = kindRules
		ss.schemas[key(k.APIVersion, k.Kind)] = s
		ss.kinds = append(ss.kinds, k)
	}
	return ss, nil
}

// Group returns the group in k's apiVersion.
func (k Kind) Group() string {
	group, _, _ := strings.Cut(k.APIVersion, "/")
	return group
}

// FileName returns the required file name for the schema of k. lib/kinds/schema.nix builds the same
// name.
func FileName(k Kind) string {
	group, version, _ := strings.Cut(k.APIVersion, "/")
	return group + "_" + version + "_" + k.Kind + ".json"
}

// KindsInDir returns the kinds of the schema files in dir, in the order of the file names. It reads
// only the names, which must have the form of FileName. The returned kinds therefore have only
// APIVersion and Kind. Directories and other names are skipped.
func KindsInDir(dir string) ([]Kind, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var kinds []Kind
	for _, e := range entries {
		base, ok := strings.CutSuffix(e.Name(), ".json")
		parts := strings.Split(base, "_")
		if !ok || e.IsDir() || len(parts) != 3 {
			continue
		}
		kinds = append(kinds, Kind{APIVersion: parts[0] + "/" + parts[1], Kind: parts[2]})
	}
	return kinds, nil
}

// decodeDoc decodes the JSON document from the file at path. It uses jsonschema.UnmarshalJSON,
// which keeps numbers exact.
func decodeDoc(data []byte, path string) (any, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return doc, nil
}

// kindOf reads "x-chalkos-kind" from a schema document. It returns the kind and the rules declared
// there, and refuses unknown keys.
func kindOf(doc any, path string) (Kind, []Rule, error) {
	m, ok := doc.(map[string]any)
	if !ok {
		return Kind{}, nil, fmt.Errorf("%s: not a JSON object", path)
	}
	xk, ok := m[kindKeyword].(map[string]any)
	if !ok {
		return Kind{}, nil, fmt.Errorf("%s: has no %s object", path, kindKeyword)
	}
	var d kindDecl
	if err := decodeStrict(xk, &d); err != nil {
		return Kind{}, nil, fmt.Errorf("%s: %s: %w", path, kindKeyword, err)
	}
	if d.Group == "" || d.Version == "" || d.Kind == "" {
		return Kind{}, nil, fmt.Errorf("%s: %s is missing group, version or kind", path, kindKeyword)
	}
	if err := takesOf(d.Rules); err != nil {
		return Kind{}, nil, fmt.Errorf("%s: %s: rules: %w", path, kindKeyword, err)
	}
	// An embedded object may be a Secret, which services must not find in the world-readable
	// config.
	if !d.Withheld && embedsObjects(m) {
		return Kind{}, nil, fmt.Errorf("%s: the spec embeds objects, which may hold Secrets, so %s sets withheld", path, kindKeyword)
	}
	return Kind{APIVersion: d.Group + "/" + d.Version, Kind: d.Kind, Multiple: d.Multiple, Withheld: d.Withheld}, d.Rules, nil
}

// embedsObjects reports whether a schema, given as a JSON value, marks an embedded object at any
// level.
func embedsObjects(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		if v[embeddedObjectKeyword] == true {
			return true
		}
		for _, x := range v {
			if embedsObjects(x) {
				return true
			}
		}
	case []any:
		for _, x := range v {
			if embedsObjects(x) {
				return true
			}
		}
	}
	return false
}

// Kinds returns the kinds the schemas declare.
func (s *Schemas) Kinds() []Kind {
	return append([]Kind(nil), s.kinds...)
}

// Files returns the schema files by name, as LoadFiles takes them. The caller must not change them.
func (s *Schemas) Files() map[string][]byte { return s.files }

// Kind returns the kind with this apiVersion and name, and whether the schemas declare it.
func (s *Schemas) Kind(apiVersion, kind string) (Kind, bool) {
	i := slices.IndexFunc(s.kinds, func(k Kind) bool { return k.APIVersion == apiVersion && k.Kind == kind })
	if i < 0 {
		return Kind{}, false
	}
	return s.kinds[i], true
}

// Withheld reports whether the schemas declare the kind with this apiVersion and name as withheld
// from the node's services. It is false for a kind they do not declare.
func (s *Schemas) Withheld(apiVersion, kind string) bool {
	k, _ := s.Kind(apiVersion, kind)
	return k.Withheld
}

// Validate checks a document against the schema of its apiVersion and kind. The document must be
// decoded with jsonschema.UnmarshalJSON, which keeps numbers exact.
func (s *Schemas) Validate(doc map[string]any) error {
	apiVersion, _ := doc["apiVersion"].(string)
	docKind, _ := doc["kind"].(string)
	sch, ok := s.schemas[key(apiVersion, docKind)]
	if !ok {
		return fmt.Errorf("does not accept kind %q of apiVersion %q", docKind, apiVersion)
	}
	if err := sch.Validate(doc); err != nil {
		name := ""
		if md, ok := doc["metadata"].(map[string]any); ok {
			name, _ = md["name"].(string)
		}
		return fmt.Errorf("%s %q: %s", docKind, name, explain(err, docKind, name))
	}
	return nil
}

// ReadMetadata reads the metadata.json of an image directory. It refuses a version that this
// package does not read.
func ReadMetadata(dir string) (Metadata, error) {
	b, err := os.ReadFile(filepath.Join(dir, "metadata.json"))
	if err != nil {
		return Metadata{}, err
	}
	md, err := ParseMetadata(b)
	if err != nil {
		return Metadata{}, fmt.Errorf("%s: %w", dir, err)
	}
	return md, nil
}

// ParseMetadata checks the version before it decodes the other fields, because their types may
// change in future versions. The version must be present, even if it is zero.
func ParseMetadata(data []byte) (Metadata, error) {
	var header struct {
		Version json.RawMessage `json:"schemaVersion"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Metadata{}, fmt.Errorf("parse metadata.json: %w", err)
	}
	if header.Version == nil {
		return Metadata{}, fmt.Errorf("metadata.json: missing schemaVersion")
	}
	var version *int
	if err := json.Unmarshal(header.Version, &version); err != nil || version == nil {
		return Metadata{}, fmt.Errorf("metadata.json: schemaVersion must be an integer")
	}
	if *version != metadataVersion {
		return Metadata{}, fmt.Errorf("metadata schemaVersion %d is not supported; this chalkos reads version %d", *version, metadataVersion)
	}
	var md Metadata
	if err := json.Unmarshal(data, &md); err != nil {
		return Metadata{}, fmt.Errorf("parse metadata.json: %w", err)
	}
	return md, nil
}

// compileSchema compiles a decoded schema document. Its URL contains only the file name, because
// jsonschema would misread a path with '%', '#' or '?' in it.
func compileSchema(c *jsonschema.Compiler, doc any, path, name string) (s *jsonschema.Schema, err error) {
	// The library panics on some schemas, such as one with a multipleOf too small for math/big. A
	// bad schema must not crash chalkd or chalkctl.
	defer func() {
		if r := recover(); r != nil {
			s, err = nil, fmt.Errorf("%s: the schema does not compile: %v", path, r)
		}
	}()
	id := "chalkos:///schemas/" + name
	if err := c.AddResource(id, doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s, err = c.Compile(id)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, locate(err, doc))
	}
	return s, nil
}

// noLoader refuses to load any schema. A schema may refer to itself, to the image's other schemas
// and to the JSON Schema metaschemas, which the compiler already has. Without noLoader the compiler
// would also read files.
type noLoader struct{}

func (noLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("a schema may refer only to the image's schemas, not to %s", url)
}

// Multiple is left out of the key, because the schema does not depend on it.
func key(apiVersion, kind string) Kind {
	return Kind{APIVersion: apiVersion, Kind: kind}
}

// explain returns only the leaf causes of a schema validation error, one per line. It drops the
// header "jsonschema validation failed with ..." and the allOf, anyOf and $ref nodes, which only
// group the causes.
func explain(err error, docKind, name string) string {
	verr, ok := err.(*jsonschema.ValidationError)
	if !ok {
		return err.Error()
	}
	var lines []string
	for _, leaf := range leafCauses(verr) {
		lines = append(lines, "- "+leafText(leaf, docKind, name))
	}
	// The library walks maps in random order, so the causes come in a different order on each run.
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// leafText returns the text explain shows for one failed assertion in the document of kind docKind
// called name. If a name is reserved, the kinds module refuses it with a "not" on metadata.name.
// The library would only say that 'not' failed, so leafText explains it.
func leafText(e *jsonschema.ValidationError, docKind, name string) string {
	if _, ok := e.ErrorKind.(*kind.Not); ok && slices.Equal(e.InstanceLocation, []string{"metadata", "name"}) {
		return fmt.Sprintf("at '/metadata/name': the name %q is reserved: fields that reference a %s use it for something other than a document", name, docKind)
	}
	return e.Error()
}

// leafCauses returns the assertions that failed, from anywhere below e. In an anyOf it drops the
// branches that fail only on the JSON type if another branch fails for a more specific reason.
func leafCauses(e *jsonschema.ValidationError) []*jsonschema.ValidationError {
	if len(e.Causes) == 0 {
		return []*jsonschema.ValidationError{e}
	}
	causes := e.Causes
	if _, ok := e.ErrorKind.(*kind.AnyOf); ok {
		if better := dropTypeMismatches(causes); better != nil {
			causes = better
		}
	}
	var leaves []*jsonschema.ValidationError
	for _, c := range causes {
		leaves = append(leaves, leafCauses(c)...)
	}
	return leaves
}

// dropTypeMismatches returns the branches of an anyOf that fail for more than a wrong JSON type. It
// returns nil if that is none or all of them, and the caller then keeps every branch.
func dropTypeMismatches(causes []*jsonschema.ValidationError) []*jsonschema.ValidationError {
	var kept []*jsonschema.ValidationError
	for _, c := range causes {
		if isBareTypeMismatch(c) {
			continue
		}
		kept = append(kept, c)
	}
	if len(kept) == 0 || len(kept) == len(causes) {
		return nil
	}
	return kept
}

// isBareTypeMismatch reports whether e says only that the instance has the wrong JSON type. If the
// schema is reached through $ref, as for networkd's sections, that error is wrapped in a
// kind.Reference. The check therefore also follows such chains with a single cause.
func isBareTypeMismatch(e *jsonschema.ValidationError) bool {
	if _, ok := e.ErrorKind.(*kind.Type); ok {
		return len(e.Causes) == 0
	}
	if _, ok := e.ErrorKind.(*kind.Reference); ok && len(e.Causes) == 1 {
		return isBareTypeMismatch(e.Causes[0])
	}
	return false
}
