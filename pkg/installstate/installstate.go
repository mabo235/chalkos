// Package installstate reads and writes the files that an install leaves on STATE: the node's
// credentials and trust, its config slot, and the marker that says that the node is installed.
// chalkd's installer writes them to the node's disk. chalkctl node state writes them to the
// directory that a container of the container platform mounts as /state.
package installstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/fencefile"
	"github.com/chalkos-dev/chalkos/pkg/pki"
	"github.com/chalkos-dev/chalkos/pkg/trustlists"
)

// marker is the file on STATE that marks the node as installed. An install writes it last. Without
// it the node is not installed, and the install can run again.
const marker = "installed"

// ConfigDir is the directory on STATE with the config slots, one per image by its root hash.
const ConfigDir = "config"

// Dir is the directory on STATE with chalkd's credentials and trust. Only root can access it. The
// files below are in it.
const Dir = "chalkd"

// Files in Dir:
//
//   - NodeCertificateFile has the node's chain and key.
//   - CAFile has the certificates of the cluster CAs that the node trusts. It is a bundle, which
//     containerd and the registry can read too.
//   - TrustFile has the node's cluster, its node issuers and the signed lists, in the format of
//     TrustJSON.
const (
	NodeCertificateFile = "node.pem"
	CAFile              = "ca.crt"
	TrustFile           = "trust.json"
)

// Installed reports whether the STATE mounted at stateDir has the installed marker. It only returns
// false without an error if the marker does not exist. Any other failure is an error, so that a
// caller cannot mistake an unreadable STATE for an empty one.
func Installed(stateDir string) (bool, error) {
	_, err := os.Stat(filepath.Join(stateDir, marker))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("check whether the node is installed: %w", err)
	}
}

// MarkInstalled writes the installed marker. It contains the time.
func MarkInstalled(stateDir string, now time.Time) error {
	return atomicfile.WriteFile(filepath.Join(stateDir, marker), []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o644)
}

// Files are the files on STATE that make a machine a node.
type Files struct {
	// NodeFile is the content of chalkd/node.pem: the node certificate, that of the node issuer,
	// and the key. The function NodeFile creates it.
	NodeFile []byte
	// CA is the content of chalkd/ca.crt: the cluster CAs in PEM.
	CA []byte
	// Trust is the content of chalkd/trust.json, from TrustJSON. If it is empty, no file is
	// written.
	Trust []byte
	// Fence is the initial fence for STATE. If it is nil, none is written.
	Fence *fencefile.Record
	// Config is the config slot, including the identity, for the image that the node boots.
	Config slot.Stored
}

// WriteIdentity writes f to the STATE at stateDir: chalkd/, which only root can access because it
// has the node's key, and the config slot of the image with the root hash.
func WriteIdentity(stateDir string, f Files, rootHash []byte) error {
	chalkdDir := filepath.Join(stateDir, Dir)
	if err := atomicfile.MkdirAll(chalkdDir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(chalkdDir, 0o700); err != nil {
		return err
	}
	type file struct {
		path string
		data []byte
		perm fs.FileMode
	}
	// The chain and the key are in one file, so that they can only be replaced together.
	files := []file{{NodeCertificateFile, f.NodeFile, 0o600}, {CAFile, f.CA, 0o644}}
	if len(f.Trust) > 0 {
		files = append(files, file{TrustFile, f.Trust, 0o644})
	}
	for _, f := range files {
		if err := atomicfile.WriteFile(filepath.Join(chalkdDir, f.path), f.data, f.perm); err != nil {
			return err
		}
	}
	if f.Fence != nil {
		if err := fencefile.Write(stateDir, *f.Fence); err != nil {
			return err
		}
	}
	// The identity is in the slot, so that the boot applies it together with the documents it was
	// made from.
	if err := slot.Write(slot.Dir(filepath.Join(stateDir, ConfigDir), rootHash), f.Config); err != nil {
		return fmt.Errorf("store the config: %w", err)
	}
	return nil
}

// NodeFile returns the content of chalkd/node.pem. certificate is the node certificate followed by
// that of its node issuer, and ca has the cluster CAs. All are PEM. It returns an error if the
// certificate does not chain through the node issuer to the cluster CAs. The dates are not checked,
// because the node's clock may not be set yet.
func NodeFile(certificate, key, ca []byte) ([]byte, error) {
	cred, err := pki.VerifyNode(string(certificate), string(key), string(ca), time.Time{})
	if err != nil {
		return nil, err
	}
	return pki.NodeFile(cred, string(ca))
}

// Trust returns the content of trust.json for a trust bundle.
func Trust(b *nodev1.TrustBundle) trustlists.File {
	return trustlists.File{
		Cluster: b.GetCluster(), NodeIssuer: string(b.GetNodeIssuer()), Generation: b.GetGeneration(),
		Revocations: signedList(b.GetRevocations()), Retired: signedList(b.GetRetired()),
		CrossSigned: string(b.GetCrossSigned()),
	}
}

// TrustJSON returns the encoded content of TrustFile for a trust bundle, in the format that chalkd
// writes.
func TrustJSON(b *nodev1.TrustBundle) ([]byte, error) {
	data, err := json.MarshalIndent(Trust(b), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func signedList(l *nodev1.SignedList) *trustlists.SignedList {
	if l == nil {
		return nil
	}
	return &trustlists.SignedList{Version: l.Version, List: l.List, Signature: l.Signature}
}
