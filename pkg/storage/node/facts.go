package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/chalkos-dev/chalkos/pkg/constants"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/tool"
)

// The facts about the machine's disks and keyslots that chalkos-storage reports to the storage
// rules. The rules see what the config changes from the documents and the recorded section.
const (
	FactDisks    = "disks"
	FactFallback = "fallback"
)

// factsInput is what a command fact reads on standard input: the config by apiVersion, kind and
// name, and the inputs that the fact declares.
type factsInput struct {
	Config         map[string]map[string]map[string]json.RawMessage `json:"config"`
	FallbackSecret string                                           `json:"fallbackSecret"`
}

// Facts returns a fact as JSON for the input of a command fact. which is disks or fallback.
func (s *Storage) Facts(ctx context.Context, which string, input []byte) ([]byte, error) {
	var in factsInput
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, fmt.Errorf("read the input: %w", err)
	}
	var v any
	var err error
	switch which {
	case FactDisks:
		var refs map[string]storage.Ref
		if refs, err = volumeDisks(in.Config); err == nil {
			v, err = s.DiskFacts(refs)
		}
	case FactFallback:
		v, err = s.FallbackFacts(ctx, in.FallbackSecret)
	default:
		return nil, fmt.Errorf("no fact %q; the facts are %s and %s", which, FactDisks, FactFallback)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// volumeDisks returns the disk reference of each Volume document that has its own disk. The keys
// are the volume names, which are also the names of the disks.
func volumeDisks(config map[string]map[string]map[string]json.RawMessage) (map[string]storage.Ref, error) {
	refs := map[string]storage.Ref{}
	for name, raw := range config[constants.APIVersion("storage")]["Volume"] {
		var doc struct {
			Spec struct {
				Disk *storage.DiskRef `json:"disk"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("Volume %q: %w", name, err)
		}
		if doc.Spec.Disk == nil {
			continue
		}
		ref, err := doc.Spec.Disk.Ref()
		if err != nil {
			return nil, fmt.Errorf("Volume %q: disk: %w", name, err)
		}
		refs[name] = ref
	}
	return refs, nil
}

// DiskFact is what the node finds out about the disk of a volume that has its own disk.
type DiskFact struct {
	// Ref is the delivered reference in the form used in messages.
	Ref string `json:"ref"`
	// Pinned is true if the node has pinned a disk with this name. Identity is the identity of that
	// disk.
	Pinned   bool   `json:"pinned"`
	Identity string `json:"identity"`
	// Changed is true if the reference differs from the one by which the disk was pinned. Only a
	// changed reference is resolved. Found is then the identity of the disk it finds, and Same is
	// true if that is the pinned disk. If it finds none, Error says why. ErrorKind is noDisk if no
	// disk matches, listDisks if the node cannot list its disks, and other for any other error.
	Changed   bool   `json:"changed"`
	Found     string `json:"found"`
	Same      bool   `json:"same"`
	Error     string `json:"error"`
	ErrorKind string `json:"errorKind"`
	// Present is true if the pinned disk is plugged in. PresentError says why this is unknown, for
	// example because two disks have its identity.
	Present      bool   `json:"present"`
	PresentError string `json:"presentError"`
}

// DiskFacts resolves the disk references of the volumes and compares them with the disks the node
// has pinned. The keys are volume names.
func (s *Storage) DiskFacts(refs map[string]storage.Ref) (map[string]DiskFact, error) {
	pins, err := storage.ReadPins(s.PinsFile())
	if err != nil {
		return nil, err
	}
	out := map[string]DiskFact{}
	for name, ref := range refs {
		f := DiskFact{Ref: ref.String()}
		if pin, ok := pins.Disks[name]; ok {
			f.Pinned, f.Identity = true, pin.Identity.String()
			if pin.Ref != ref {
				f.Changed = true
				d, err := s.Host.Resolve(ref)
				switch {
				case errors.Is(err, storage.ErrNoDisk):
					f.Error, f.ErrorKind = err.Error(), "noDisk"
				case errors.Is(err, storage.ErrListDisks):
					f.Error, f.ErrorKind = err.Error(), "listDisks"
				case err != nil:
					f.Error, f.ErrorKind = err.Error(), "other"
				default:
					f.Found, f.Same = d.Identity.String(), d.Identity.Same(pin.Identity)
				}
			}
			if _, found, err := s.Host.Find(pin.Identity); err != nil {
				f.PresentError = err.Error()
			} else {
				f.Present = found
			}
		}
		out[name] = f
	}
	return out, nil
}

// FallbackFact says whether the fallback secret delivered with the config opens the node's fallback
// keyslot.
type FallbackFact struct {
	Sent bool `json:"sent"`
	// Matches is null if no secret was sent or the node has no fallback keyslot to check it
	// against.
	Matches *bool `json:"matches"`
}

// FallbackFacts checks the fallback secret against an existing password keyslot. This prevents a
// mistyped password from giving a new volume a different fallback than the others. It uses the
// first volume with such a keyslot: STATE, then VAR, then the other encrypted volumes in
// storage.json. If there is none, or the node has no fallback, nothing is checked. It only reads
// the devices.
func (s *Storage) FallbackFacts(ctx context.Context, secret string) (FallbackFact, error) {
	if secret == "" {
		return FallbackFact{}, nil
	}
	f := FallbackFact{Sent: true}
	kept, err := storage.ReadSection(s.SectionFile())
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return FallbackFact{}, err
	}
	if kept.Fallback == storage.FallbackNone {
		return f, nil
	}
	pins, err := storage.ReadPins(s.PinsFile())
	if err != nil {
		return FallbackFact{}, err
	}
	// Volumes without a partition in pins are left out. The check needs only one keyslot, and STATE
	// or VAR almost always has one.
	volumes, err := EncryptedVolumes(kept, pins, slices.Collect(maps.Keys(kept.Volumes)), s.bootPartition, true)
	if err != nil {
		return FallbackFact{}, err
	}
	if kept.Encryption == storage.EncryptionTPM2 {
		volumes = append([]EncryptedVolume{{"state", filepath.Join(s.BootPartitions, "state")}}, volumes...)
	}
	for _, v := range volumes {
		dev := v.Device
		dump, err := tool.Run(ctx, s.Run, "cryptsetup", "luksDump", "--dump-json-metadata", dev)
		if err != nil {
			return FallbackFact{}, fmt.Errorf("read the keyslots of %s to check the fallback secret: %w", dev, err)
		}
		slots, err := passwordSlots(dump)
		if err != nil {
			return FallbackFact{}, fmt.Errorf("read the keyslots of %s to check the fallback secret: %w", dev, err)
		}
		if len(slots) == 0 {
			continue
		}
		matches := false
		f.Matches = &matches
		for _, slot := range slots {
			// The secret is passed on standard input, because every process can see arguments.
			// cryptsetup reads a key file from stdin unchanged and does not trim a newline.
			_, err := s.Run.Exec(ctx, tool.Cmd{Name: "cryptsetup", Args: []string{"open", "--test-passphrase", "--key-slot=" + slot, "--key-file=-", dev}, Stdin: []byte(secret)})
			var te *tool.Error
			switch {
			case err == nil:
				matches = true
				return f, nil
			case errors.As(err, &te) && te.Code == 2:
				// cryptsetup exits with 2 if no keyslot accepts the passphrase.
				continue
			default:
				return FallbackFact{}, fmt.Errorf("check the fallback secret against %s: %w", dev, err)
			}
		}
		return f, nil
	}
	return f, nil
}

// passwordSlots returns the keyslots of a LUKS2 header that no token refers to, in numeric order.
// systemd-cryptenroll treats them as password slots. The fallback keyslot is one of them. The TPM2
// keyslot is not, because it has a token.
func passwordSlots(dump []byte) ([]string, error) {
	var header struct {
		Keyslots map[string]json.RawMessage `json:"keyslots"`
		Tokens   map[string]struct {
			Keyslots []string `json:"keyslots"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal(dump, &header); err != nil {
		return nil, fmt.Errorf("parse the LUKS2 header: %w", err)
	}
	tokened := map[string]bool{}
	for _, t := range header.Tokens {
		for _, slot := range t.Keyslots {
			tokened[slot] = true
		}
	}
	var slots []int
	for slot := range header.Keyslots {
		n, err := strconv.Atoi(slot)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("the LUKS2 header has the keyslot %q", slot)
		}
		if !tokened[slot] {
			slots = append(slots, n)
		}
	}
	slices.Sort(slots)
	var out []string
	for _, n := range slots {
		out = append(out, strconv.Itoa(n))
	}
	return out, nil
}
