// Package imagetest builds small chalkos disk images for tests. An image has an ESP with
// systemd-boot and a UKI, the store's hash tree and the store. A repart-output.json describes them.
package imagetest

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/chalkos-dev/chalkos/pkg/fatfs"
	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/uki/ukitest"
	"github.com/chalkos-dev/chalkos/pkg/verity"
)

// Image describes a test image. Its store has 300 blocks made from Seed, Name and Platform, so
// images that differ in one of these have different root hashes.
type Image struct {
	Name, Platform, Seed string
	// BlockSize is the block size of the store's dm-verity. The default is 512.
	BlockSize int
	// Edit changes the UKI's os-release. By default this has the image ID chalkos, an empty
	// IMAGE_VERSION, the image's name and platform, and three boot tries.
	Edit func(osRelease map[string]string)
}

// NeedTools skips the test unless all the tools are on PATH.
func NeedTools(t testing.TB, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not in PATH", tool)
		}
	}
}

// Write writes the image's chalkos.raw and repart-output.json into dir, which it creates if needed.
// It returns the root hash of the image's store. The ESP is at offset 0 of the raw image.
func Write(t testing.TB, dir string, img Image) []byte {
	t.Helper()
	blockSize := img.BlockSize
	if blockSize == 0 {
		blockSize = 512
	}
	store := bytes.Repeat([]byte(img.Seed+img.Name+img.Platform), 300*blockSize)[:300*blockSize]
	tree, root, err := verity.Tree(bytes.NewReader(store), verity.Superblock{DataBlockSize: uint32(blockSize), HashBlockSize: uint32(blockSize), DataBlocks: 300, Salt: []byte(img.Seed)})
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	ukiPath := filepath.Join(work, "uki.efi")
	loader := filepath.Join(work, "systemd-boot.efi")
	write(t, loader, ukitest.Build(map[string][]byte{".text": []byte("systemd-boot")}))
	osRelease := map[string]string{
		"IMAGE_ID": "chalkos", "IMAGE_VERSION": "", "CHALKOS_IMAGE": img.Name, "CHALKOS_PLATFORM": img.Platform, "CHALKOS_BOOT_TRIES": "3",
	}
	if img.Edit != nil {
		img.Edit(osRelease)
	}
	write(t, ukiPath, ukitest.UKI(osRelease, fmt.Sprintf("init=/x usrhash=%x", root)))
	const espSize, treeSize, storeSize = 4 << 20, 64 << 10, 2 << 20
	raw := make([]byte, espSize+treeSize+storeSize)
	copy(raw[espSize:], tree)
	copy(raw[espSize+treeSize:], store)
	write(t, filepath.Join(dir, "chalkos.raw"), raw)
	if err := image.WriteESP(filepath.Join(dir, "chalkos.raw"), 0, espSize, 0x1234abcd, []image.ESPFile{
		{From: ukiPath, To: "/EFI/Linux/chalkos_1.efi"},
		{From: loader, To: "/EFI/BOOT/BOOTX64.EFI"},
	}); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(root)[:16]
	parts, err := json.Marshal([]image.Partition{
		{Type: "esp", Label: "esp", Offset: 0, RawSize: espSize},
		{Type: "usr-x86-64-verity", Label: "store-verity_" + id, Offset: espSize, RawSize: treeSize, RootHash: hex.EncodeToString(root)},
		{Type: "usr-x86-64", Label: "store_" + id, Offset: espSize + treeSize, RawSize: storeSize, RootHash: hex.EncodeToString(root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "repart-output.json"), parts)
	return root
}

// ReadESP returns the content of the file name, such as /EFI/Linux/chalkos_1.efi, on the ESP at
// offset in the raw disk image.
func ReadESP(t testing.TB, raw string, offset int64, name string) []byte {
	t.Helper()
	esp, err := fatfs.Open(raw, offset, false)
	if err != nil {
		t.Fatal(err)
	}
	defer esp.Close()
	data, err := esp.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// WriteESP writes data to the file name on the ESP at offset in the raw disk image. It replaces an
// existing file.
func WriteESP(t testing.TB, raw string, offset int64, name string, data []byte) {
	t.Helper()
	esp, err := fatfs.Open(raw, offset, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := esp.WriteFile(name, data); err != nil {
		t.Fatal(err)
	}
	if err := esp.Close(); err != nil {
		t.Fatal(err)
	}
}

// Signer writes a Secure Boot db key, name.key, and its self-signed certificate, name.crt, into
// dir. It returns their paths and the certificate in DER.
func Signer(t testing.TB, dir, name string) (key, cert string, der []byte) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	key, cert = filepath.Join(dir, name+".key"), filepath.Join(dir, name+".crt")
	write(t, key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	write(t, cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	return key, cert, der
}

// Sign returns an EFI binary signed for Secure Boot with the key and certificate files, like
// chalkbuild sign does it.
func Sign(t testing.TB, binary []byte, key, cert string) []byte {
	t.Helper()
	signer, err := secureboot.LoadSigner(key, cert)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := secureboot.Sign(binary, signer)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// WriteDir writes a complete image directory into dir, with Write and WriteContract, and returns
// the root hash of the image's store.
func WriteDir(t testing.TB, dir string, img Image) []byte {
	t.Helper()
	root := Write(t, dir, img)
	WriteContract(t, dir, img, root)
	return root
}

// WriteContract writes the contract files of an image directory into dir: a schema, a repart
// definition, the facts of a flavor named test, and metadata.json. The metadata has the image's
// name and platform and the root hash. It also has the revision abc123 and the tag v1, which its
// annotations repeat.
func WriteContract(t testing.TB, dir string, img Image, root []byte) {
	t.Helper()
	md := fmt.Sprintf(`{"schemaVersion": 0, "id": "chalkos", "revision": "abc123", "tag": "v1", "name": %q, "platform": %q, "rootHash": %q, "kinds": [],
		"annotations": {"org.opencontainers.image.revision": "abc123", "org.opencontainers.image.version": "v1"}}`, img.Name, img.Platform, hex.EncodeToString(root))
	write(t, filepath.Join(dir, "metadata.json"), []byte(md))
	write(t, filepath.Join(dir, "schemas", "test.example.org_v1alpha1_Test.json"), []byte(`{"x-chalkos-kind": {"group": "test.example.org", "version": "v1alpha1", "kind": "Test", "multiple": false}}`))
	write(t, filepath.Join(dir, "repart.d", "00-esp.conf"), []byte("[Partition]\nType=esp\n"))
	write(t, filepath.Join(dir, "facts", "test.json"), []byte(`{"answer": 42}`))
}

// WriteDefinitions replaces the repart definition from WriteContract with those of a complete
// system region, for tests of an install or a pull. They are in dir's repart.d: an ESP of 4 MiB,
// two store slots for x86-64, and STATE. In each slot, the hash tree partition has 64 KiB and the
// store partition has the size of its content.
func WriteDefinitions(t testing.TB, dir string) {
	t.Helper()
	defs := filepath.Join(dir, "repart.d")
	if err := os.RemoveAll(defs); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"00-esp.conf":            "[Partition]\nType=esp\nFormat=vfat\nSizeMinBytes=4M\nSizeMaxBytes=4M\n",
		"10-store-verity-a.conf": "[Partition]\nType=usr-x86-64-verity\nSizeMinBytes=64K\nSizeMaxBytes=64K\n",
		"20-store-a.conf":        "[Partition]\nType=usr-x86-64\n",
		"30-store-verity-b.conf": "[Partition]\nType=usr-x86-64-verity\nLabel=_empty\nSizeMinBytes=64K\nSizeMaxBytes=64K\n",
		"40-store-b.conf":        "[Partition]\nType=usr-x86-64\nLabel=_empty\n",
		"50-state.conf":          "[Partition]\nType=" + storage.PartitionType("state") + "\nLabel=state\nFormat=ext4\nEncrypt=tpm2\n",
	} {
		write(t, filepath.Join(defs, name), []byte(text))
	}
}

// write writes a file and creates its directory.
func write(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
