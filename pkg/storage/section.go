// Package storage reads a node's storage section. It finds and pins disks, writes repart
// definitions, and lists the changes from a recorded section to a delivered one. Package node
// applies the section on the node.
package storage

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

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

const (
	// SystemDisk is the name of the disk that the node booted from. It has the system region and
	// VAR.
	SystemDisk = "system"
	// VarVolume is the name of the volume mounted at /var.
	VarVolume = "var"
	// StateDir is where a node mounts STATE.
	StateDir = "/state"
	// EncryptionTPM2 seals the volume's LUKS2 key to the TPM. EncryptionNone leaves the volume
	// unencrypted.
	EncryptionTPM2 = "tpm2"
	EncryptionNone = "none"
	// The fallback unlocks a volume if the TPM does not unseal it. FallbackRecoveryKey uses the
	// node's recovery key, and FallbackPassword the operator's password. With FallbackNone such a
	// volume can only be reset.
	FallbackRecoveryKey = "recovery-key"
	FallbackPassword    = "password"
	FallbackNone        = "none"
)

// NoFallbackSecret is the end of the refusal of a new TPM2-encrypted volume if the node has a
// fallback but the request has no fallback secret. checkFallback in chalkd uses it. The built-in
// Volume rule in modules/node/kinds/builtin/storage.nix has the same text. Both refusals have the
// reason NO_FALLBACK_SECRET, which chalkd matches. No code matches the text.
const NoFallbackSecret = "no fallback secret was sent"

// Section is the storage section of a node identity. It comes from the node's config and is
// recorded on the node in /state/storage/storage.json.
type Section struct {
	Disks   map[string]Disk   `json:"disks"`
	Volumes map[string]Volume `json:"volumes"`
	// Fallback is what unlocks a volume if the TPM does not unseal it: recovery-key, password or
	// none.
	Fallback string `json:"fallback"`
	// Encryption is the node's encryption policy, tpm2 or none. It applies to STATE.
	Encryption string `json:"encryption"`
}

// Disk is a disk with volumes of the node, and the repart definitions for it.
type Disk struct {
	Ref Ref `json:"ref"`
	// Seed is the UUID from which repart derives partition UUIDs.
	Seed string `json:"seed"`
	// Repart maps definition file names to repart.d contents.
	Repart map[string]string `json:"repart"`
}

// Volume is a partition and how the node uses it. An empty string is null in JSON.
type Volume struct {
	Disk       string `json:"disk"`
	Label      string `json:"label"`
	Format     string `json:"format"`
	MountPoint string `json:"mountPoint"`
	Encryption string `json:"encryption"`
	Size       string `json:"size"`
	// Exec mounts the volume with exec, so that programs on it can run. The default is noexec.
	Exec bool `json:"exec"`
}

// Ref is a reference to a disk, by a /dev path or by a selector.
type Ref struct {
	Path     string
	Selector Selector
}

// Selector matches disks by their properties. Empty fields match any disk.
type Selector struct {
	// Model is a glob such as "Samsung SSD 990*".
	Model  string `json:"model,omitempty"`
	Serial string `json:"serial,omitempty"`
	WWN    string `json:"wwn,omitempty"`
	// Size is a comparison such as ">= 1T".
	Size string `json:"size,omitempty"`
	// Type is nvme, ssd or hdd.
	Type string `json:"type,omitempty"`
}

// UnmarshalJSON reads a reference that is either a string with a /dev path or a selector object.
func (r *Ref) UnmarshalJSON(data []byte) error {
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte(`"`)) {
		return json.Unmarshal(data, &r.Path)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(&r.Selector)
}

// MarshalJSON writes the reference in the form that UnmarshalJSON reads: the path as a string, or
// the selector as an object if there is no path.
func (r Ref) MarshalJSON() ([]byte, error) {
	if r.Path != "" {
		return json.Marshal(r.Path)
	}
	return json.Marshal(r.Selector)
}

func (r Ref) String() string {
	if r.Path != "" {
		return r.Path
	}
	var parts []string
	for _, f := range []struct{ key, value string }{
		{"model", r.Selector.Model}, {"serial", r.Selector.Serial}, {"wwn", r.Selector.WWN},
		{"size", r.Selector.Size}, {"type", r.Selector.Type},
	} {
		if f.value != "" {
			parts = append(parts, fmt.Sprintf("%s %q", f.key, f.value))
		}
	}
	return strings.Join(parts, ", ")
}

// ReadSection reads a recorded storage section. If the file is missing, the error matches
// fs.ErrNotExist. Unknown fields are ignored, because after a rollback an older image boots with a
// section that a newer one recorded.
func ReadSection(path string) (Section, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Section{}, err
	}
	var s Section
	if err := json.Unmarshal(data, &s); err != nil {
		return Section{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return s, nil
}

// SectionFile returns the path of the storage section as applied, on a STATE mounted at stateDir.
func SectionFile(stateDir string) string { return filepath.Join(stateDir, "storage", "storage.json") }

// WriteSection writes the section to path in the form that ReadSection reads. Only root can read
// the file.
func WriteSection(path string, s Section) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, data, 0o600)
}

// WriteDefinitions writes each disk's repart definitions to dir/<disk>/ and removes definition
// files that are no longer in the section. It refuses an invalid section, because its names could
// lead outside dir.
func WriteDefinitions(dir string, s Section) error {
	if err := s.Validate(); err != nil {
		return err
	}
	for name, disk := range s.Disks {
		diskDir := filepath.Join(dir, name)
		if err := os.MkdirAll(diskDir, 0o755); err != nil {
			return err
		}
		old, err := filepath.Glob(filepath.Join(diskDir, "*.conf"))
		if err != nil {
			return err
		}
		for _, path := range old {
			if _, keep := disk.Repart[filepath.Base(path)]; !keep {
				if err := os.Remove(path); err != nil {
					return err
				}
			}
		}
		for file, text := range disk.Repart {
			if err := os.WriteFile(filepath.Join(diskDir, file), []byte(text), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// Equal reports whether the disks have the same reference, seed and repart definitions.
func (d Disk) Equal(other Disk) bool {
	return d.Ref == other.Ref && d.Seed == other.Seed && maps.Equal(d.Repart, other.Repart)
}

// PartitionTypes returns the GPT type UUIDs that the disk's definitions set with Type=, in lower
// case.
func (d Disk) PartitionTypes() map[string]bool {
	types := map[string]bool{}
	for _, text := range d.Repart {
		for _, line := range strings.Split(text, "\n") {
			key, value, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(key) == "Type" {
				types[strings.ToLower(strings.TrimSpace(value))] = true
			}
		}
	}
	return types
}

// volumeOfDefinition returns the volume of a definition file. For "60-data.conf" it is "data".
func volumeOfDefinition(file string) string {
	_, name, _ := strings.Cut(strings.TrimSuffix(file, ".conf"), "-")
	return name
}

// DiskNames returns the section's disk names in a stable order, the system disk first.
func (s Section) DiskNames() []string {
	names := make([]string, 0, len(s.Disks))
	for name := range s.Disks {
		if name != SystemDisk {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if _, ok := s.Disks[SystemDisk]; ok {
		names = append([]string{SystemDisk}, names...)
	}
	return names
}

var (
	// validName matches volume names, which are also disk names and partition labels. They have at
	// most 32 characters and start and end with a letter or digit.
	validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)
	// validDefinitionFile matches the name of a repart.d file. It allows no path and no hidden
	// file.
	validDefinitionFile = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.conf$`)
	// mountPointPattern excludes characters from mount points that would change the meaning of a
	// unit file.
	mountPointPattern = regexp.MustCompile(`^(/[A-Za-z0-9._-]+)+$`)
)

// reservedNames are the labels of the system region and VAR, and the name of the system disk. A
// volume with one of the labels would have the same link below /dev/disk/chalk-boot as a partition
// of the image. A volume with the name of the system disk would replace the disk's entry in the
// rendered section.
var reservedNames = []string{"esp", "store", "store-verity", "state", VarVolume, SystemDisk}

// forbiddenMountPoints are the mount points of the root, the store, STATE and VAR. No volume may be
// mounted on them, or below /nix and /state.
var forbiddenMountPoints = []string{"/", "/nix", StateDir, "/var"}

// ValidName reports whether name is a valid volume name. The name is also the label of the
// partition and the name of the volume's own disk. It has at most 32 lower-case letters, digits and
// dashes, and starts and ends with a letter or digit.
func ValidName(name string) bool { return validName.MatchString(name) }

// Reserved reports whether the image uses name itself, as a label of the system region, as VAR's
// label or as the name of the system disk. Every section has the volume var, but no Volume document
// may have that name.
func Reserved(name string) bool { return slices.Contains(reservedNames, name) }

// SafeMountPoint reports whether a volume other than VAR may be mounted at p. p must be an absolute
// path of A-Z, a-z, 0-9, ., _ and -, without . or .. as a component. It must not be /, /nix, /state
// or /var, or be below /nix or /state. The path is written unchanged into the volume's mount unit.
func SafeMountPoint(p string) bool {
	if !mountPointPattern.MatchString(p) || slices.Contains(forbiddenMountPoints, p) ||
		strings.HasPrefix(p, "/nix/") || strings.HasPrefix(p, StateDir+"/") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// Validate checks a section that the node did not render itself, such as one that chalkd receives
// or that another slot recorded. It applies the rules for Volume documents (ValidName, Reserved,
// SafeMountPoint). Names, labels and mount points must be safe, mount points must be unique, and
// definition files must stay inside their directory.
func (s Section) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for _, name := range slices.Sorted(maps.Keys(s.Disks)) {
		if !ValidName(name) {
			add("disk name %q must match %s", name, validName)
			continue
		}
		for _, file := range slices.Sorted(maps.Keys(s.Disks[name].Repart)) {
			if !validDefinitionFile.MatchString(file) {
				add("disk %s: definition file %q must be a plain file name ending in .conf", name, file)
			}
		}
	}
	mounts := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(s.Volumes)) {
		v := s.Volumes[name]
		if !ValidName(name) {
			add("volume name %q must match %s", name, validName)
			continue
		}
		if v.Label != name {
			add("volume %s has the label %q; a volume's label is its name", name, v.Label)
		}
		if name == VarVolume {
			if v.Disk != SystemDisk || v.MountPoint != "/var" {
				add("VAR must be on the system disk and mounted at /var")
			}
		} else if Reserved(name) {
			add("volume name %s is reserved", name)
		}
		if _, ok := s.Disks[v.Disk]; !ok {
			add("volume %s is on the unknown disk %q", name, v.Disk)
		}
		if v.MountPoint == "" {
			continue
		}
		if other, ok := mounts[v.MountPoint]; ok {
			add("volumes %s and %s have the same mount point %s", other, name, v.MountPoint)
		}
		mounts[v.MountPoint] = name
		if name != VarVolume && !SafeMountPoint(v.MountPoint) {
			add("volume %s: mount point %q must be an absolute path of A-Z, a-z, 0-9, ., _ and -, other than /, /nix, /state and /var, and not below /nix or /state", name, v.MountPoint)
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid storage section: %s", strings.Join(problems, "; "))
	}
	return nil
}
