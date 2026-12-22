// Package nodeconfig applies the running image's config slot on the node. It writes the identity to
// /run/chalkos/node.json and sets the hostname. It writes the documents for the units that are
// granted config kinds. At boot it also renders the image's outputs, the files a flavor derives
// from the documents; every later delivery renders them again.
package nodeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/outputs"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/platform"
	"github.com/chalkos-dev/chalkos/pkg/schema"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// Loader applies config slots. Its fields say where to read the slots and where to write the
// identity, documents, credentials and outputs. Tests point the paths at temporary directories.
type Loader struct {
	// Slots is the directory of the node's config slots on STATE, one per image. Cmdline is the
	// file with the running kernel's command line. Its usrhash= identifies the running image and
	// therefore its slot.
	Slots, Cmdline string
	// RunDir receives node.json, config/, credentials/ and materials/.
	RunDir string
	// Materials is the directory of the node's materials on STATE. Units read the materials granted
	// to them below RunDir/materials.
	Materials string
	// Contract is the contract of the running image. Its schemas identify the secretRef fields of
	// documents. It also lists the units granted config kinds, and the outputs and validators whose
	// programs Render runs.
	Contract    *contract.Contract
	SetHostname func(string) error
	// Render runs the programs of the outputs and validators. NodeCertificate is the path of the
	// node certificate on STATE. The subject of the certificate is the node's name, which renderers
	// read.
	Render          outputs.Renderer
	NodeCertificate string
}

// LoaderUnder returns the Loader of a node whose file system is below root. Outputs are rendered
// below root too. The caller must set the contract, SetHostname and the way to run renderers:
// Default does the last two for the running node, and tests set their own.
func LoaderUnder(root string) Loader {
	at := func(path string) string { return filepath.Join(root, path) }
	return Loader{
		RunDir:          at("/run/chalkos"),
		Slots:           at(filepath.Join(storage.StateDir, installstate.ConfigDir)),
		Materials:       at(filepath.Join(storage.StateDir, "materials")),
		Cmdline:         at("/proc/cmdline"),
		Render:          outputs.Renderer{Root: at(outputs.DefaultRoot)},
		NodeCertificate: at(filepath.Join(storage.StateDir, installstate.Dir, installstate.NodeCertificateFile)),
	}
}

// Default returns the Loader of the running node. It sets the node's hostname and runs the
// renderers in the outputs' sandboxes. The container platform sees the kernel command line of its
// host, so there the image's store is read from platform.Cmdline. The caller loads the contract
// from contract.DefaultDir.
func Default() Loader {
	l := LoaderUnder("/")
	if platform.Container() {
		l.Cmdline = platform.Cmdline
	}
	l.SetHostname = func(name string) error { return syscall.Sethostname([]byte(name)) }
	l.Render = outputs.Default()
	return l
}

// identityFields are the fields of the identity that the loader needs.
type identityFields struct {
	Hostname string `json:"hostname"`
}

// Slot returns the directory of the running image's config slot. It is named after the root hash in
// the usrhash= of the kernel command line.
func (l Loader) Slot() (string, error) {
	hash, err := uki.RunningHash(l.Cmdline)
	if err != nil {
		return "", err
	}
	return slot.Dir(l.Slots, hash), nil
}

// Load applies the running image's config slot. It does nothing on a node without slots, such as
// the installer. If all slots belong to other images, it fails. The boot's health check then fails,
// and a counted boot falls back to an image that has config.
func (l Loader) Load() error {
	slots, err := slot.List(l.Slots)
	if err != nil {
		return fmt.Errorf("list the config slots: %w", err)
	}
	if len(slots) == 0 {
		return nil
	}
	stored, err := l.readSlot()
	if err != nil {
		return err
	}
	if err := l.Apply(stored.Identity); err != nil {
		return err
	}
	if err := l.writeConfig(stored); err != nil {
		return err
	}
	return l.renderAtBoot(stored.Documents)
}

// readSlot reads the running image's slot, which must exist.
func (l Loader) readSlot() (slot.Stored, error) {
	dir, err := l.Slot()
	if err != nil {
		return slot.Stored{}, err
	}
	stored, found, err := slot.Read(dir)
	if err != nil {
		return slot.Stored{}, fmt.Errorf("read the config slot %s: %w", dir, err)
	}
	if !found {
		return slot.Stored{}, fmt.Errorf("STATE holds no config for the running image %s: no install or upgrade wrote config for it", filepath.Base(dir))
	}
	return stored, nil
}

// LoadConfig writes the running image's slot for the units that read it. Documents go below
// RunDir/config without their Secrets. The secret values of each granted unit go below
// RunDir/credentials/<unit>.
func (l Loader) LoadConfig() error {
	stored, err := l.readSlot()
	if err != nil {
		return err
	}
	return l.writeConfig(stored)
}

// writeConfig writes a slot's documents. It does not check them again, because a slot is only
// stored after its documents pass the image's schemas. A slot without documents still gets empty
// directories, so that units can load their credentials.
func (l Loader) writeConfig(stored slot.Stored) error {
	// A unit without kinds loads no credentials and needs no directory.
	kinds := map[string][]string{}
	for unit, c := range l.Contract.Services {
		if len(c.Kinds) > 0 {
			kinds[unit] = c.Kinds
		}
	}
	if err := slot.WriteRuntime(l.RunDir, stored.Documents, l.Contract.Schemas, kinds); err != nil {
		return err
	}
	// Units start after the config is written, so none needs a restart for a changed grant.
	_, err := l.GrantMaterials()
	return err
}

// GrantMaterials writes the files of the granted materials the node has below
// RunDir/materials/<unit>, in the layout of materials.Grant. A unit granted materials.Node gets the
// node's own certificate and key. GrantMaterials returns the units whose files changed.
func (l Loader) GrantMaterials() ([]string, error) {
	grants, err := l.grants()
	if err != nil {
		return nil, err
	}
	changed, err := materials.Grant(l.RunDir, grants, l.Materials, l.NodeFiles)
	if err != nil {
		return nil, fmt.Errorf("grant the materials: %w", err)
	}
	return changed, nil
}

// StaleGrants returns the units whose files below RunDir/materials differ from what GrantMaterials
// would write now, sorted by name.
func (l Loader) StaleGrants() ([]string, error) {
	grants, err := l.grants()
	if err != nil {
		return nil, err
	}
	return materials.Stale(l.RunDir, grants, l.Materials, l.NodeFiles)
}

// NodeFiles returns the node's own certificate and key as the files of the pseudo-material
// materials.Node.
func (l Loader) NodeFiles() (materials.Files, error) {
	data, err := os.ReadFile(l.NodeCertificate)
	if err != nil {
		return materials.Files{}, err
	}
	return materials.NodeFiles(data)
}

// GrantedUnits returns the units the image grants materials to, sorted by name.
func (l Loader) GrantedUnits() ([]string, error) {
	grants, err := l.grants()
	return slices.Sorted(maps.Keys(grants)), err
}

// grants returns the materials the image grants to each unit.
func (l Loader) grants() (map[string][]string, error) {
	if l.Contract.Secrets == nil {
		return nil, nil
	}
	d, err := materials.Decode(l.Contract.Secrets)
	if err != nil {
		return nil, err
	}
	return d.GrantTo, nil
}

// Apply writes the identity to node.json and sets the hostname.
func (l Loader) Apply(data []byte) error {
	var id identityFields
	if err := json.Unmarshal(data, &id); err != nil {
		return fmt.Errorf("parse the identity: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(l.RunDir, "node.json"), data, 0o644); err != nil {
		return err
	}
	if id.Hostname != "" {
		if err := l.SetHostname(id.Hostname); err != nil {
			return fmt.Errorf("set the hostname: %w", err)
		}
	}
	return nil
}

// RenderOutputs renders and checks every output of the image and stages the ones that pass. docs is
// a config set with its defaults filled in, and name is the node's name. schemas identify the
// secretRef fields of docs; nil means the image's own schemas. Services do not see the result until
// it is swapped in.
func (l Loader) RenderOutputs(ctx context.Context, name string, docs config.Redacted, schemas *schema.Schemas) (*outputs.Staged, []outputs.Failure) {
	if schemas == nil {
		schemas = l.Contract.Schemas
	}
	return l.Render.Render(ctx, l.Contract.Outputs, outputs.Input{Node: name, Documents: docs, Schemas: schemas})
}

// OutputStates returns the states of the outputs the node serves now. docs is the config they were
// rendered from, including its references to Secrets. schemas work as in RenderOutputs.
func (l Loader) OutputStates(docs config.Redacted, schemas *schema.Schemas) (map[string]outputs.State, error) {
	if schemas == nil {
		schemas = l.Contract.Schemas
	}
	states := map[string]outputs.State{}
	for name, d := range l.Contract.Outputs {
		var err error
		if states[name], err = outputs.Live(d, outputs.Input{Documents: docs, Schemas: schemas}); err != nil {
			return nil, fmt.Errorf("output %s: %w", name, err)
		}
	}
	return states, nil
}

// renderAtBoot renders the slot's outputs into the empty /run and swaps in the ones that pass. It
// does not run validators, because a slot is only written after its image's checker passes it. A
// failed output or an unreadable node certificate fails the boot's config, and with it the health
// check.
func (l Loader) renderAtBoot(docs []config.Document) error {
	if len(l.Contract.Outputs) == 0 {
		return nil
	}
	name, err := l.nodeName()
	if err != nil {
		return fmt.Errorf("the node's name for its outputs: %w", err)
	}
	staged, failures := l.RenderOutputs(context.Background(), name, config.Redact(docs), nil)
	defer staged.Discard()
	errs := []error{staged.Swap()}
	if len(failures) > 0 {
		errs = append(errs, outputs.RecordFailures(l.Render.Root, failures), outputs.Join(failures))
	}
	return errors.Join(errs...)
}

// nodeName returns the subject of the node certificate. chalkd renders outputs for the same name.
func (l Loader) nodeName() (string, error) {
	data, err := os.ReadFile(l.NodeCertificate)
	if err != nil {
		return "", err
	}
	cert, err := pki.FirstCertificate(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", l.NodeCertificate, err)
	}
	if cert.Subject.CommonName == "" {
		return "", fmt.Errorf("%s names no node", l.NodeCertificate)
	}
	return cert.Subject.CommonName, nil
}
