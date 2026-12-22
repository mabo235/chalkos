package sdk

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/installstate"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// NodeStateDir says where NodeState writes a node's STATE, and what goes into it besides the node's
// own configuration.
type NodeStateDir struct {
	// Path must not exist, or be empty. A directory with files may be another node's state.
	Path string
	// RootHash is the root hash of the image's store. NodeState writes the config slot of that
	// image.
	RootHash []byte
	// Fence is the fence of the cluster's last command, which STATE starts with, as after an
	// install. With nil, no fence is written.
	Fence *fencefile.Record
}

// NodeState writes the STATE of a container node into s.Path. The container platform has no
// install, so NodeState writes what an install in place would leave on the node: the node
// certificate from the cluster's node issuer, the cluster CAs and the trust, the fence, the storage
// section and the config slot of the image. The installed marker comes last.
//
// d is what Check returned for r.Documents against the image's contract c. The node gets its
// materials with its first config apply, as it does after an install. A container node has no disk,
// so its SystemDisk must set encryption mode none and fallback none. A failed write leaves no files
// behind.
func NodeState(s NodeStateDir, r InstallRequest, c Contract, d Delivery) error {
	if err := checkEmpty(s.Path); err != nil {
		return err
	}
	if st := d.Identity.Storage; st.Encryption != storage.EncryptionNone || st.Fallback != storage.FallbackNone {
		return fmt.Errorf("node %s's SystemDisk sets encryption %s with fallback %s: a container node has no disk, so its SystemDisk sets encryption mode none and fallback none", r.Node, st.Encryption, st.Fallback)
	}
	header, err := NewInstallHeader(r, d)
	if err != nil {
		return err
	}
	img, err := c.Checker()
	if err != nil {
		return err
	}
	stored, err := img.Stored(r.Node, r.Documents)
	if err != nil {
		return err
	}
	ca := []byte(pki.Bundle(string(header.Trust.GetClusterCa())))
	nodeFile, err := installstate.NodeFile(header.NodeCertificate, header.NodeKey, ca)
	if err != nil {
		return err
	}
	trust, err := installstate.TrustJSON(header.Trust)
	if err != nil {
		return err
	}
	now := r.Now
	if now.IsZero() {
		now = time.Now()
	}
	files := installstate.Files{NodeFile: nodeFile, CA: ca, Trust: trust, Fence: s.Fence, Config: stored}
	return writeState(s.Path, func() error {
		if err := storage.WriteSection(storage.SectionFile(s.Path), d.Identity.Storage); err != nil {
			return err
		}
		if err := installstate.WriteIdentity(s.Path, files, s.RootHash); err != nil {
			return err
		}
		return installstate.MarkInstalled(s.Path, now)
	})
}

// checkEmpty refuses a directory that contains files. A missing directory passes.
func checkEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case len(entries) > 0:
		return fmt.Errorf("%s is not empty: remove it to write the node's state anew, which gives the node a new identity", dir)
	}
	return nil
}

// writeState creates dir if it is missing, and runs write. dir must be empty or missing. After a
// failure it removes what was written, and dir if it created it, so that the command can run again.
func writeState(dir string, write func() error) error {
	_, err := os.Stat(dir)
	made := errors.Is(err, fs.ErrNotExist)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := write(); err != nil {
		if made {
			_ = os.RemoveAll(dir)
			return err
		}
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			_ = os.RemoveAll(filepath.Join(dir, e.Name()))
		}
		return err
	}
	return nil
}
