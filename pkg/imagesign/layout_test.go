package imagesign

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/chalkos-dev/chalkos/pkg/image/imagetest"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/ociimage/ocitest"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
)

// unsignedLayout writes the layout of a test image to dir/unsigned. It returns its path and the
// digest of its manifest.
func unsignedLayout(t *testing.T, dir string) (string, string) {
	t.Helper()
	in := filepath.Join(dir, "in")
	img := imagetest.Image{Name: "node-metal", Platform: "metal", Seed: "1"}
	imagetest.WriteDir(t, in, img)
	out := filepath.Join(dir, "unsigned")
	return out, ocitest.Layout(t, in, out).String()
}

// TestSignLayout checks that the UKI and the boot loader are signed in a new layout. The header,
// store, hash tree and contract stay the same, and the input does not change.
func TestSignLayout(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in, before := unsignedLayout(t, dir)
	out := filepath.Join(dir, "signed")
	digest, err := SignLayout(context.Background(), in, out, key, cert)
	if err != nil {
		t.Fatal(err)
	}
	if digest.String() == before {
		t.Error("the signed layout has the unsigned manifest")
	}
	signed := ocitest.ReadLayout(t, out).Root
	if d, _ := signed.Digest(); d != digest {
		t.Errorf("the signed layout names %s, SignLayout returned %s", d, digest)
	}
	certs, err := readCerts(cert)
	if err != nil {
		t.Fatal(err)
	}
	for _, mt := range []types.MediaType{ociimage.UKIType, ociimage.BootLoaderType} {
		l, err := ociimage.Layer(signed, mt)
		if err != nil {
			t.Fatal(err)
		}
		rc, _ := l.Compressed()
		data, _ := io.ReadAll(rc)
		rc.Close()
		if err := secureboot.VerifyAgainst(bytes.NewReader(data), int64(len(data)), certs); err != nil {
			t.Errorf("%s: %v", mt, err)
		}
	}
	original := ocitest.ReadLayout(t, in).Root
	if d, _ := original.Digest(); d.String() != before {
		t.Errorf("the input layout changed to %s", d)
	}
	for _, mt := range []types.MediaType{ociimage.StoreType, ociimage.HashTreeType, ociimage.ContractType} {
		a, _ := ociimage.Layer(original, mt)
		b, _ := ociimage.Layer(signed, mt)
		da, _ := a.Digest()
		db, _ := b.Digest()
		if da != db {
			t.Errorf("%s changed from %s to %s", mt, da, db)
		}
	}
	ha, _ := ociimage.ReadHeader(original)
	hb, _ := ociimage.ReadHeader(signed)
	if ha != hb {
		t.Errorf("header changed from %+v to %+v", ha, hb)
	}
}

// TestSignLayoutRefusesACorruptUKI checks that signing fails and writes no output if the UKI in the
// layout does not match the digest in the manifest.
func TestSignLayoutRefusesACorruptUKI(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in, _ := unsignedLayout(t, dir)
	img := ocitest.ReadLayout(t, in).Root
	l, err := ociimage.Layer(img, ociimage.UKIType)
	if err != nil {
		t.Fatal(err)
	}
	d, err := l.Digest()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(in, "blobs", d.Algorithm, d.Hex)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data[len(data)-1] ^= 1
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "signed")
	if _, err := SignLayout(context.Background(), in, out, key, cert); err == nil {
		t.Error("SignLayout over a corrupt UKI = nil error")
	}
	if _, err := os.Stat(out); err == nil || !os.IsNotExist(err) {
		t.Errorf("out = %v, want it to stay absent", err)
	}
}

// TestSignLayoutNeedsANewDirectory checks that an existing output is refused before anything is
// signed.
func TestSignLayoutNeedsANewDirectory(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in, _ := unsignedLayout(t, dir)
	out := filepath.Join(dir, "signed")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := SignLayout(context.Background(), in, out, key, cert); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Errorf("SignLayout = %v", err)
	}
}

// SignLayout refuses an image of the container format, and the error names the format.
func TestSignLayoutRefusesAContainerImage(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in := filepath.Join(dir, "oci")
	if _, err := ociimage.WriteLayout(context.Background(), ocitest.ContainerImage(t, strings.Repeat("cd", 32)), in); err != nil {
		t.Fatal(err)
	}
	if _, err := SignLayout(context.Background(), in, filepath.Join(dir, "signed"), key, cert); !errors.Is(err, ErrNoSecureBoot) ||
		!strings.Contains(err.Error(), "holds an image of the container format") {
		t.Errorf("SignLayout = %v", err)
	}
}

// A layout with a signed UKI but an unsigned boot loader does not pass verification.
func TestVerifyLayoutRequiresSignedBootLoader(t *testing.T) {
	dir := t.TempDir()
	key, cert, _ := imagetest.Signer(t, dir, "db")
	in, _ := unsignedLayout(t, dir)
	out := filepath.Join(dir, "signed")
	if _, err := SignLayout(t.Context(), in, out, key, cert); err != nil {
		t.Fatal(err)
	}
	unsigned := ocitest.ReadLayout(t, in)
	path := filepath.Join(dir, "unsigned.efi")
	if err := extractLayer(unsigned.Root, ociimage.BootLoaderType, path); err != nil {
		t.Fatal(err)
	}
	loader, err := ociimage.FileBlob(ociimage.BootLoaderType, path)
	if err != nil {
		t.Fatal(err)
	}
	mixed, err := ociimage.Replace(ocitest.ReadLayout(t, out).Root, loader)
	if err != nil {
		t.Fatal(err)
	}
	err = VerifyLayout(t.Context(), ocitest.Manifests(t, mixed), cert)
	if !errors.Is(err, ErrSignatureRejected) || !strings.Contains(err.Error(), "boot loader") {
		t.Errorf("verification with unsigned boot loader = %v", err)
	}
}
