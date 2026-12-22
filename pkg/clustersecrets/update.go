package clustersecrets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
)

// ErrPartChanged is returned if a save is refused because the run's part of the file has changed
// since the run read it. Another run of the cluster or a manual edit has written to it.
var ErrPartChanged = errors.New("the run's part of the secrets file changed")

// PartChangedError is an ErrPartChanged with the store version the run read and the one it found.
type PartChangedError struct {
	Read, Have uint64
}

func (e *PartChangedError) Error() string {
	return fmt.Sprintf("the secrets file changed since the run read it (store version %d, now %d)", e.Read, e.Have)
}

func (e *PartChangedError) Is(target error) bool { return target == ErrPartChanged }

// runPart is the part of the file that belongs to a run: everything that a rotation, a revocation,
// a delivery or a bring-up changes. Writers outside a run, such as chalkctl client new, only change
// the longest client lifetime, for which Merge takes the maximum.
type runPart struct {
	CA                 Material             `json:"ca"`
	NodeIssuer         Material             `json:"nodeIssuer"`
	Materials          map[string]*Material `json:"materials"`
	Rotation           *Rotation            `json:"rotation"`
	TrustGeneration    uint64               `json:"trustGeneration"`
	Revocations        SignedList           `json:"revocations"`
	Retired            SignedList           `json:"retired"`
	PendingRevocations []PendingRevocation  `json:"pendingRevocations"`
	Initialized        *Initialized         `json:"initialized"`
}

func (s Secrets) runPart() runPart {
	return runPart{s.CA, s.NodeIssuer, s.Materials, s.Rotation, s.TrustGeneration, s.Revocations, s.Retired, s.PendingRevocations, s.Initialized}
}

// Part returns the digest of the run's part of s.
func Part(s Secrets) string {
	data, _ := json.Marshal(s.runPart())
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Merge returns fresh, the current content of the file, with the part of run written into it. read
// is the Part of the copy that the run last loaded, and readVersion is its store version. If the
// part in fresh has changed since then, the error is a *PartChangedError.
//
// The store version stays that of fresh; the writer increases it. The longest client lifetime is
// the maximum of both, because a client issued meanwhile may have raised it.
func Merge(fresh, run Secrets, read string, readVersion uint64) (Secrets, error) {
	if Part(fresh) != read {
		return Secrets{}, &PartChangedError{Read: readVersion, Have: fresh.StoreVersion}
	}
	out, err := fresh.Clone()
	if err != nil {
		return Secrets{}, err
	}
	mine, err := run.Clone()
	if err != nil {
		return Secrets{}, err
	}
	out.CA, out.NodeIssuer, out.Materials, out.Rotation = mine.CA, mine.NodeIssuer, mine.Materials, mine.Rotation
	out.TrustGeneration, out.Revocations, out.Retired = mine.TrustGeneration, mine.Revocations, mine.Retired
	out.PendingRevocations, out.Initialized = mine.PendingRevocations, mine.Initialized
	out.LongestClientLifetime = max(out.LongestClientLifetime, mine.LongestClientLifetime)
	return out, nil
}

// Codec decodes and encodes a secrets file as plain JSON, age or SOPS, with a command's identities.
// Update calls Decode before Encode, so a codec may keep state between them. SOPS needs this
// because it patches the ciphertext it read.
type Codec interface {
	Decode(data []byte) (Secrets, error)
	Encode(s Secrets) ([]byte, error)
}

// JSONCodec is the Codec for a plaintext secrets file.
type JSONCodec struct{}

func (JSONCodec) Decode(data []byte) (Secrets, error) { return ReadJSON(data) }
func (JSONCodec) Encode(s Secrets) ([]byte, error)    { return s.Encode() }

// Rotating reports whether a rotation is in progress.
func (s Secrets) Rotating() bool { return s.Rotation != nil }

// Wait says how to wait for the secrets file's lock. Waiting, when set, is called once if another
// command has the lock. The wait ends when Ctx does.
type Wait struct {
	Ctx     context.Context
	Waiting func()
}

// Written can be implemented by a Codec to act after the file was written, while it is still
// locked. It is for files that belong to the secrets file, such as its public half.
type Written interface {
	Written(s Secrets) error
}

// Update locks the file at path, waiting as w says, decodes it, calls change, and encodes and
// replaces it. If change returns an error, the file stays as it is. The lock is held for a single
// write, so other commands can write between the saves of a run. If the codec implements Written,
// that is called before the lock is released.
//
// The previous version is kept as in Replace. If the file already records a rotation, the previous
// version is not updated, as in Overwrite. It stays the version from before the rotation.
func Update(w Wait, path string, codec Codec, change func(*Secrets) error) error {
	lock, err := lockFileWait(w, path)
	if err != nil {
		return err
	}
	defer lock.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read the secrets file: %w", err)
	}
	s, err := codec.Decode(data)
	if err != nil {
		return err
	}
	rotating := s.Rotating()
	if err := change(&s); err != nil {
		return err
	}
	out, err := codec.Encode(s)
	if err != nil {
		return err
	}
	// The lock does not keep out an editor or a checkout. If one changed the file while it was
	// encoded, that change must not be lost.
	if again, err := os.ReadFile(path); err != nil {
		return fmt.Errorf("read the secrets file again before replacing it: %w", err)
	} else if !bytes.Equal(again, data) {
		return ErrChanged
	}
	write := Replace
	if rotating {
		write = Overwrite
	}
	err = write(path, out, 0o600)
	if _, unsynced := errors.AsType[*UnsyncedError](err); err != nil && !unsynced {
		return err
	}
	// The file was written even if its directory could not be synced.
	if after, ok := codec.(Written); ok {
		if werr := after.Written(s); werr != nil {
			return werr
		}
	}
	return err
}

// ReadLocked locks the file at path, waiting as w says, and reads and decodes it. The lock prevents
// reading while another process is inside Update.
func ReadLocked(w Wait, path string, codec Codec) (Secrets, error) {
	lock, err := lockFileWait(w, path)
	if err != nil {
		return Secrets{}, err
	}
	defer lock.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		return Secrets{}, fmt.Errorf("read the secrets file: %w", err)
	}
	return codec.Decode(data)
}

// lockFileWait takes the same lock as lockFile but waits while another command has it. It calls
// w.Waiting once if it has to wait, and returns the error of w.Ctx if that ends first.
func lockFileWait(w Wait, path string) (*os.File, error) {
	lock, err := lockFile(path)
	if !errors.Is(err, ErrLocked) {
		return lock, err
	}
	if w.Waiting != nil {
		w.Waiting()
	}
	name := path
	if real, err := filepath.EvalSymlinks(path); err == nil {
		name = real
	}
	ctx := w.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	lock, err = atomicfile.LockContext(ctx, name+".lock", 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock the secrets file: %w", err)
	}
	return lock, nil
}
