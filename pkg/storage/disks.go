// The comments // --8<-- mark the section the docs include.

package storage

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Host finds the node's disks through sysfs, the udev database and /dev.
type Host struct {
	SysRoot  string // /sys
	UdevRoot string // /run/udev/data
	DevRoot  string // /dev
}

// DefaultHost reads the running system.
func DefaultHost() Host {
	return Host{SysRoot: "/sys", UdevRoot: "/run/udev/data", DevRoot: "/dev"}
}

// Identity identifies a physical disk independently of its device name.
type Identity struct {
	WWN    string `json:"wwn,omitempty"`
	Serial string `json:"serial,omitempty"`
	Model  string `json:"model,omitempty"`
	// Path is udev's ID_PATH. A disk without WWN and serial has no other identifier.
	Path string `json:"path,omitempty"`
	Size uint64 `json:"size"`
	Type string `json:"type"`
}

// --8<-- [start:same]

// Same reports whether two identities describe the same physical disk. It compares the strongest
// identifier that both have, so a pinned disk still matches after its udev entry gains a WWN.
//
// The path decides only if one side has neither WWN nor serial. If each disk has a WWN or serial
// that the other lacks, nothing shows that they are the same, so they do not match. The path alone
// would also match a replacement disk in the same bay. It therefore needs an equal size, and an
// equal model if both report one.
func (i Identity) Same(other Identity) bool {
	switch {
	case i.WWN != "" && other.WWN != "":
		return i.WWN == other.WWN
	case i.Serial != "" && other.Serial != "":
		return i.Serial == other.Serial && i.Model == other.Model
	case i.unique() && other.unique():
		return false
	default:
		return i.Path != "" && i.Path == other.Path && i.Size == other.Size &&
			(i.Model == "" || other.Model == "" || i.Model == other.Model)
	}
}

// --8<-- [end:same]

// unique reports whether the identity has an identifier that belongs to only one disk.
func (i Identity) unique() bool { return i.WWN != "" || i.Serial != "" }

// Update adds identifiers to a pinned identity, so that later boots match the disk by its strongest
// one. If found, the identity the disk reports now, has an identifier that the pin lacks, Update
// returns found and changed is true. Otherwise it returns the pin unchanged.
func (i Identity) Update(found Identity) (updated Identity, changed bool) {
	if (i.WWN != "" || found.WWN == "") && (i.Serial != "" || found.Serial == "") && (i.Path != "" || found.Path == "") {
		return i, false
	}
	updated = found
	// Keep identifiers that the disk no longer reports, because they still identify it.
	if updated.WWN == "" {
		updated.WWN = i.WWN
	}
	if updated.Serial == "" {
		updated.Serial, updated.Model = i.Serial, i.Model
	}
	if updated.Path == "" {
		updated.Path = i.Path
	}
	return updated, true
}

// Recognisable reports whether the disk can be found again by this identity. Identical disks share
// model, size and type, so these are not enough.
func (i Identity) Recognisable() bool {
	return i.WWN != "" || i.Serial != "" || i.Path != ""
}

func (i Identity) String() string {
	parts := []string{fmt.Sprintf("model %q", i.Model), "size " + formatSize(i.Size)}
	if i.Serial != "" {
		parts = append(parts, fmt.Sprintf("serial %q", i.Serial))
	}
	if i.WWN != "" {
		parts = append(parts, "wwn "+i.WWN)
	}
	if i.Serial == "" && i.WWN == "" && i.Path != "" {
		parts = append(parts, "path "+i.Path)
	}
	return strings.Join(parts, ", ")
}

// BlockDisk is a whole disk of the node.
type BlockDisk struct {
	// Name is the kernel name, such as nvme0n1.
	Name string
	// Device is the path of the device node, such as /dev/nvme0n1.
	Device   string
	Identity Identity
}

func (d BlockDisk) String() string { return d.Device + " (" + d.Identity.String() + ")" }

// Prefixes of the kernel names of block devices on which a volume can never be.
var virtualPrefixes = []string{"loop", "ram", "zram", "dm-", "md", "sr", "nbd", "fd"}

// Virtual reports whether the kernel name belongs to a block device that chalkos never uses as a
// disk, such as a loop device or a CD-ROM.
func Virtual(name string) bool { return hasAnyPrefix(name, virtualPrefixes) }

// Disks returns the node's whole disks, sorted by kernel name.
func (h Host) Disks() ([]BlockDisk, error) {
	entries, err := os.ReadDir(filepath.Join(h.SysRoot, "block"))
	if err != nil {
		return nil, err
	}
	var disks []BlockDisk
	for _, e := range entries {
		name := e.Name()
		if Virtual(name) {
			continue
		}
		d, err := h.disk(name)
		if err != nil {
			return nil, fmt.Errorf("disk %s: %w", name, err)
		}
		if d.Identity.Size > 0 {
			disks = append(disks, d)
		}
	}
	slices.SortFunc(disks, func(a, b BlockDisk) int { return strings.Compare(a.Name, b.Name) })
	return disks, nil
}

func (h Host) disk(name string) (BlockDisk, error) {
	dir := filepath.Join(h.SysRoot, "block", name)
	size, props, err := h.readBlock(dir)
	if err != nil {
		return BlockDisk{}, fmt.Errorf("disk %s: %w", name, err)
	}
	id := Identity{
		WWN:    props["ID_WWN"],
		Serial: props["ID_SERIAL_SHORT"],
		Model:  strings.ReplaceAll(props["ID_MODEL"], "_", " "),
		Path:   props["ID_PATH"],
		Size:   size,
	}
	if id.Serial == "" {
		id.Serial = props["ID_SERIAL"]
	}
	if id.Model == "" {
		id.Model, _ = readTrimmed(filepath.Join(dir, "device", "model"))
	}
	rotational, _ := readTrimmed(filepath.Join(dir, "queue", "rotational"))
	switch {
	case strings.HasPrefix(name, "nvme"):
		id.Type = "nvme"
	case rotational == "0":
		id.Type = "ssd"
	default:
		id.Type = "hdd"
	}
	return BlockDisk{Name: name, Device: "/dev/" + name, Identity: id}, nil
}

// ErrNoDisk matches an error of Resolve if no disk fits the reference. It does not match if several
// disks fit or if the disks cannot be listed.
var ErrNoDisk = errors.New("no disk matches the reference")

// noDisk is a Resolve error that matches ErrNoDisk and keeps its own message.
type noDisk struct{ error }

func (e noDisk) Is(target error) bool { return target == ErrNoDisk }
func (e noDisk) Unwrap() error        { return e.error }

// ErrListDisks matches an error of Resolve or Find if the node's disks cannot be listed. The
// reference or identity is then not the cause.
var ErrListDisks = errors.New("list the disks")

// list returns the disks for Resolve and Find, with an error that matches ErrListDisks.
func (h Host) list() ([]BlockDisk, error) {
	disks, err := h.Disks()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrListDisks, err)
	}
	return disks, nil
}

// Resolve returns the disk that matches the reference. It is an error if none or several match.
func (h Host) Resolve(ref Ref) (BlockDisk, error) {
	if ref.Path != "" {
		return h.ResolvePath(ref.Path)
	}
	disks, err := h.list()
	if err != nil {
		return BlockDisk{}, err
	}
	var matches []BlockDisk
	for _, d := range disks {
		ok, err := ref.Selector.Matches(d.Identity)
		if err != nil {
			return BlockDisk{}, err
		}
		if ok {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return BlockDisk{}, noDisk{fmt.Errorf("no disk matches %s; disks: %s", ref, listDisks(disks))}
	default:
		return BlockDisk{}, fmt.Errorf("%d disks match %s, refusing to choose: %s", len(matches), ref, listDisks(matches))
	}
}

// ResolvePath returns the disk at a /dev path. It follows symlinks such as /dev/disk/by-id/....
func (h Host) ResolvePath(p string) (BlockDisk, error) {
	rel, ok := strings.CutPrefix(p, "/dev/")
	if !ok {
		return BlockDisk{}, fmt.Errorf("%s is not below /dev", p)
	}
	root, err := filepath.EvalSymlinks(h.DevRoot)
	if err != nil {
		return BlockDisk{}, fmt.Errorf("%w: %w", ErrListDisks, err)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, rel))
	if errors.Is(err, fs.ErrNotExist) {
		return BlockDisk{}, noDisk{fmt.Errorf("%s: %w", p, err)}
	}
	if err != nil {
		return BlockDisk{}, fmt.Errorf("%s: %w", p, err)
	}
	if filepath.Dir(target) != root {
		return BlockDisk{}, fmt.Errorf("%s points to %s, which is not a disk", p, target)
	}
	disks, err := h.list()
	if err != nil {
		return BlockDisk{}, err
	}
	for _, d := range disks {
		if d.Name == filepath.Base(target) {
			return d, nil
		}
	}
	return BlockDisk{}, fmt.Errorf("%s is %s, which is not a whole disk", p, "/dev/"+filepath.Base(target))
}

// Find returns the disk with a pinned identity. ok is false if there is none. It is an error if
// several disks match, because the wrong one could have another disk's partitions.
func (h Host) Find(id Identity) (disk BlockDisk, ok bool, err error) {
	disks, err := h.list()
	if err != nil {
		return BlockDisk{}, false, err
	}
	var matches []BlockDisk
	for _, d := range disks {
		if d.Identity.Same(id) {
			matches = append(matches, d)
		}
	}
	switch len(matches) {
	case 0:
		return BlockDisk{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return BlockDisk{}, false, fmt.Errorf("%d disks have the pinned identity %s, refusing to choose: %s", len(matches), id, listDisks(matches))
	}
}

// Matches reports whether a disk has every property in the selector.
func (s Selector) Matches(id Identity) (bool, error) {
	if s.Model != "" {
		ok, err := path.Match(s.Model, id.Model)
		if err != nil {
			return false, fmt.Errorf("model pattern %q: %w", s.Model, err)
		}
		if !ok {
			return false, nil
		}
	}
	if s.Serial != "" && s.Serial != id.Serial {
		return false, nil
	}
	if s.WWN != "" && normalizeWWN(s.WWN) != normalizeWWN(id.WWN) {
		return false, nil
	}
	if s.Type != "" && s.Type != id.Type {
		return false, nil
	}
	if s.Size != "" {
		return matchSize(s.Size, id.Size)
	}
	return true, nil
}

func listDisks(disks []BlockDisk) string {
	if len(disks) == 0 {
		return "none"
	}
	items := make([]string, len(disks))
	for i, d := range disks {
		items[i] = d.String()
	}
	return strings.Join(items, "; ")
}

func formatSize(bytes uint64) string {
	units := []string{"B", "K", "M", "G", "T", "P"}
	value := float64(bytes)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	return strings.TrimSuffix(strconv.FormatFloat(value, 'f', 1, 64), ".0") + units[i]
}

// readUdevProperties reads the E: lines of a udev database entry. If the entry is missing, there
// are no properties.
func readUdevProperties(path string) (map[string]string, error) {
	props := map[string]string{}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return props, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if kv, ok := strings.CutPrefix(sc.Text(), "E:"); ok {
			if k, v, ok := strings.Cut(kv, "="); ok {
				props[k] = v
			}
		}
	}
	return props, sc.Err()
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// normalizeWWN removes the 0x prefix and lowers the case, so that a WWN copied from another tool
// matches the one from udev.
func normalizeWWN(wwn string) string {
	wwn = strings.ToLower(wwn)
	return strings.TrimPrefix(wwn, "0x")
}
