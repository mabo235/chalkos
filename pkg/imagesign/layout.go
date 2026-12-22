package imagesign

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
)

// Signing and verification must cover the same boot files.
var bootFiles = []struct {
	mediaType  types.MediaType
	what, file string
	sign       func([]byte, secureboot.KeyPair) ([]byte, error)
}{
	{ociimage.UKIType, "UKI", "uki.efi", signUKI},
	{ociimage.BootLoaderType, "boot loader", "boot-loader.efi", secureboot.Sign},
}

// ErrSignatureRejected indicates that a boot file failed the certificate check.
var ErrSignatureRejected = errors.New("Secure Boot signature verification failed")

// VerifyLayout checks both boot files against the given PEM certificates after
// checking the layers' digests. It makes no claim about firmware trust or revocation.
func VerifyLayout(ctx context.Context, ms *ociimage.Manifests, cert string) error {
	if !ms.Format.SecureBoot() {
		return ErrNoSecureBoot
	}
	certs, err := readCerts(cert)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "chalkbuild-verify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for _, part := range bootFiles {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(dir, part.file)
		if err := extractLayer(ms.Root, part.mediaType, path); err != nil {
			return fmt.Errorf("read the %s: %w", part.what, err)
		}
		if err := verifyFile(path, certs); err != nil {
			return fmt.Errorf("%w for the %s: %w", ErrSignatureRejected, part.what, err)
		}
	}
	return nil
}

// SignLayout copies the OCI layout in, as written by chalkbuild oci, to the new directory out and
// signs the UKI and boot loader with the Secure Boot db key. It checks them like firmware that has
// cert in db, and returns the digest of the new manifest. If out already exists, SignLayout fails
// before it signs anything. It does not change in.
func SignLayout(ctx context.Context, in, out, key, cert string) (v1.Hash, error) {
	if err := atomicfile.CheckNew(out); err != nil {
		return v1.Hash{}, err
	}
	ms, err := ociimage.ReadLayout(ctx, in)
	if err != nil {
		return v1.Hash{}, err
	}
	if err := checkFormat(in, ms.Format); err != nil {
		return v1.Hash{}, err
	}
	img := ms.Root
	signer, err := secureboot.LoadSigner(key, cert)
	if err != nil {
		return v1.Hash{}, err
	}
	certs, err := readCerts(cert)
	if err != nil {
		return v1.Hash{}, err
	}
	dir, err := os.MkdirTemp(filepath.Dir(out), ".imagesign-")
	if err != nil {
		return v1.Hash{}, err
	}
	defer os.RemoveAll(dir)
	var signed []ociimage.Blob
	for _, part := range bootFiles {
		path := filepath.Join(dir, part.file)
		if err := extractLayer(img, part.mediaType, path); err != nil {
			return v1.Hash{}, fmt.Errorf("the %s of %s: %w", part.what, in, err)
		}
		if err := signFile(path, signer, part.sign); err != nil {
			return v1.Hash{}, err
		}
		if err := verifyFile(path, certs); err != nil {
			return v1.Hash{}, fmt.Errorf("Secure Boot would refuse the %s: %w", part.what, err)
		}
		b, err := ociimage.FileBlob(part.mediaType, path)
		if err != nil {
			return v1.Hash{}, err
		}
		signed = append(signed, b)
	}
	signedImg, err := ociimage.Replace(img, signed...)
	if err != nil {
		return v1.Hash{}, err
	}
	signedMs, err := ociimage.NewManifests(ctx, signedImg)
	if err != nil {
		return v1.Hash{}, err
	}
	return ociimage.WriteLayout(ctx, signedMs, out)
}

// extractLayer writes the layer of img with the media type to a new file at path. It fails if the
// content does not match the layer's digest (see ociimage.VerifiedReader). signFile would otherwise
// put a valid signature on a corrupted UKI or boot loader.
func extractLayer(img v1.Image, mediaType types.MediaType, path string) error {
	l, err := ociimage.Layer(img, mediaType)
	if err != nil {
		return err
	}
	vr, err := ociimage.NewVerifiedReader(l)
	if err != nil {
		return err
	}
	defer vr.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, vr); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return vr.Verify()
}
