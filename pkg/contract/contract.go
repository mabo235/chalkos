// Package contract loads an image's contract, in which the image describes itself and its config.
// The contract is one directory, /etc/chalkos on a node:
//
//   - schemas/: the schemas of the image's kinds, with their change rules;
//   - facts.json: the facts that the change rules and the effects' rules read;
//   - effects.json: what a delivery does to services;
//   - services.json: the units that are granted kinds;
//   - outputs.json and validators.json: the programs that read the node's config documents;
//   - diagnostics.json: the commands that an admin may run on the node;
//   - secrets.json: the managed materials that the image's flavor declares. Load reads it without
//     decoding it. chalkd serves it as part of the contract, and chalkctl decodes it.
//
// Any file except schemas/ may be missing and then declares nothing. The change rules and the
// effects' rules are compiled on first use, because a boot renders the outputs without them.
//
// The image's modules already refuse invalid definitions when the image is evaluated, with a
// message that names the option. As a second defence, Load checks what chalkd needs in order to use
// the definitions safely. Examples are names that become paths, the outputs' dirs and absolute
// paths of programs. Load also checks that no program or granted unit reads Secret or withheld
// documents. chalkos-rules check adds the checks that need the image's store and units.
package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/chalkos-dev/chalkos/pkg/diagnostics"
	"github.com/chalkos-dev/chalkos/pkg/effects"
	"github.com/chalkos-dev/chalkos/pkg/facts"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/rules"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// DefaultDir is the directory of the running image's contract on a node.
const DefaultDir = "/etc/chalkos"

// The files of a contract's directory.
const (
	SchemasDir      = "schemas"
	FactsFile       = "facts.json"
	EffectsFile     = "effects.json"
	ServicesFile    = "services.json"
	OutputsFile     = "outputs.json"
	ValidatorsFile  = "validators.json"
	DiagnosticsFile = "diagnostics.json"
	// SecretsFile has the same value as materials.File. It is repeated here so that chalkos-rules,
	// which loads contracts, does not link the materials package.
	SecretsFile = "secrets.json"
	// FlavorFactsFile has the facts of the image's flavor as a JSON object. Orchestration
	// expressions read it as node.image.
	FlavorFactsFile = "flavor-facts.json"
)

// Contract is an image's contract, loaded and checked. It is safe for concurrent use.
type Contract struct {
	// Dir is the directory the contract was loaded from. It is empty for a contract made from
	// schemas.
	Dir         string
	Schemas     *schema.Schemas
	Facts       map[string]facts.Definition
	Effects     map[string]effects.Definition
	Services    map[string]effects.Service
	Outputs     map[string]outputs.Definition
	Validators  map[string]outputs.Validator
	Diagnostics map[string]diagnostics.Definition
	// Secrets is the unchanged content of the image's secrets.json, or nil if the image has none.
	Secrets []byte
	// FlavorFacts is the unchanged content of the image's flavor-facts.json, or nil if the flavor
	// has none.
	FlavorFacts []byte
	// NodeCertificate says how the image's nodes renew their node certificates.
	NodeCertificate NodeCertificate
	// StatusFiles are the certificates and trusted keys of the image's services that Status
	// reports.
	StatusFiles StatusFiles

	// The rules are compiled on first use. This also works for a Contract that was not made by
	// Load.
	rulesOnce   sync.Once
	ruleSet     *rules.Set
	rulesErr    error
	effectsOnce sync.Once
	effectRules []*rules.EffectRule
	effectsErr  error
}

// Rules returns the change rules of the schemas. They are compiled once, on first use. The error
// lists every rule that does not compile. A contract without schemas has no rules.
func (c *Contract) Rules() (*rules.Set, error) {
	c.rulesOnce.Do(func() { c.ruleSet, c.rulesErr = rules.Compile(c.Schemas) })
	return c.ruleSet, c.rulesErr
}

// EffectRules returns the rules of the effects that have one, sorted by the effects' names. They
// are compiled once, on first use. The error lists every rule that does not compile.
func (c *Contract) EffectRules() ([]*rules.EffectRule, error) {
	c.effectsOnce.Do(func() {
		var errs []error
		for _, name := range slices.Sorted(maps.Keys(c.Effects)) {
			// An effect without a rule only depends on its outputs and kinds.
			if when := c.Effects[name].When; when != "" {
				r, err := rules.CompileEffect(name, when)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				c.effectRules = append(c.effectRules, r)
			}
		}
		if c.effectsErr = errors.Join(errs...); c.effectsErr != nil {
			c.effectRules = nil
		}
	})
	return c.effectRules, c.effectsErr
}

// An Option changes how Load reads a contract.
type Option func(*options)

type options struct {
	renderRoot string
}

// RenderRoot sets the directory below which the node renders the outputs. Load checks the outputs'
// dirs against it. The default is outputs.DefaultRoot.
func RenderRoot(root string) Option {
	return func(o *options) { o.renderRoot = root }
}

// Load loads the contract in the directory dir. It refuses schemas that do not compile and
// definitions that chalkd could not use. The error lists all of them.
func Load(dir string, opts ...Option) (*Contract, error) {
	o := options{renderRoot: outputs.DefaultRoot}
	for _, opt := range opts {
		opt(&o)
	}
	c := &Contract{Dir: dir}
	var err error
	if c.Schemas, err = schema.LoadSchemas(filepath.Join(dir, SchemasDir)); err != nil {
		err = fmt.Errorf("the image's schemas: %w", err)
	}
	// errors.Join ignores nil errors.
	errs := []error{err}
	c.Facts, err = facts.Read(filepath.Join(dir, FactsFile))
	errs = append(errs, err)
	c.Effects, err = effects.Read(filepath.Join(dir, EffectsFile))
	errs = append(errs, err)
	c.Services, err = effects.ReadServices(filepath.Join(dir, ServicesFile))
	errs = append(errs, err)
	c.Outputs, err = outputs.Read(filepath.Join(dir, OutputsFile), o.renderRoot)
	errs = append(errs, err)
	c.Validators, err = outputs.ReadValidators(filepath.Join(dir, ValidatorsFile))
	errs = append(errs, err)
	c.Diagnostics, err = diagnostics.Read(filepath.Join(dir, DiagnosticsFile))
	errs = append(errs, err)
	if c.Secrets, err = os.ReadFile(filepath.Join(dir, SecretsFile)); errors.Is(err, fs.ErrNotExist) {
		c.Secrets, err = nil, nil
	}
	errs = append(errs, err)
	c.FlavorFacts, err = ReadFlavorFacts(func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) })
	errs = append(errs, err)
	c.NodeCertificate, err = readNodeCertificate(filepath.Join(dir, NodeCertificateFile))
	errs = append(errs, err)
	c.StatusFiles, err = readStatusFiles(filepath.Join(dir, StatusFilesFile))
	errs = append(errs, err)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if err := c.checkWithheld(); err != nil {
		return nil, err
	}
	return c, nil
}

// checkWithheld refuses an output or a validator that reads documents of a withheld kind. The node
// keeps these documents out of the world-readable config. Only units that are granted the kind get
// them, as credentials.
func (c *Contract) checkWithheld() error {
	withheld := map[string]bool{}
	for _, k := range c.Schemas.Kinds() {
		// Inputs name kinds without a version, so a kind counts as withheld if any of its versions
		// is.
		withheld[k.Kind] = withheld[k.Kind] || k.Withheld
	}
	var errs []error
	check := func(file, what, name string, kinds []string) {
		for _, kind := range kinds {
			if withheld[kind] {
				errs = append(errs, fmt.Errorf("%s: %s %s: the image withholds %s documents from its programs; grant the kind to a unit, which gets them as credentials", filepath.Join(c.Dir, file), what, name, kind))
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Outputs)) {
		check(OutputsFile, string(outputs.RoleOutput), name, c.Outputs[name].Inputs)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Validators)) {
		check(ValidatorsFile, string(outputs.RoleValidator), name, c.Validators[name].Inputs)
	}
	return errors.Join(errs...)
}

// FromSchemas returns a contract made only from schema files, by name. A node's Contract call and
// an image's artifact provide these files. The contract has the schemas and their rules but no
// other definitions.
func FromSchemas(files map[string][]byte) (*Contract, error) {
	s, err := schema.LoadFiles(files)
	if err != nil {
		return nil, err
	}
	c := &Contract{Schemas: s}
	return c, nil
}

// ReadFlavorFacts reads an image's flavor-facts.json and checks that it is a JSON object. read
// returns a file of the image's contract by name. The result is nil if the image does not have the
// file.
func ReadFlavorFacts(read func(name string) ([]byte, error)) ([]byte, error) {
	data, err := read(FlavorFactsFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := CheckFlavorFacts(data); err != nil {
		return nil, fmt.Errorf("%s: %w", FlavorFactsFile, err)
	}
	return data, nil
}

// CheckFlavorFacts returns an error if data is not a JSON object.
func CheckFlavorFacts(data []byte) error {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return fmt.Errorf("the flavor's facts are not a JSON object")
	}
	return nil
}
