// Package imagesign signs the boot loader and UKIs of chalkos disk images for Secure Boot, in place
// or in a copy of an image directory. In each UKI it also signs the module policy.
package imagesign

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/atomicfile"
	"github.com/chalkos-dev/chalkos/pkg/fatfs"
	"github.com/chalkos-dev/chalkos/pkg/image"
	"github.com/chalkos-dev/chalkos/pkg/modulepolicy"
	"github.com/chalkos-dev/chalkos/pkg/secureboot"
	"github.com/chalkos-dev/chalkos/pkg/uki"
)

// SignImage signs the boot loader (/EFI/BOOT/BOOT*.EFI) and the UKIs (/EFI/Linux/*.efi) on the
// image's ESP in place. key is the PEM file with the db key and cert the one with its certificate.
// Other EFI binaries are not signed, so that nothing else on the ESP gets a db signature by
// accident. The UKI's signature also covers the store, because its command line has the verity root
// hash.
func SignImage(raw string, espOffset int64, key, cert string) error {
	signer, err := secureboot.LoadSigner(key, cert)
	if err != nil {
		return err
	}
	return signImage(raw, espOffset, signer)
}

// signImage is like SignImage but takes the loaded signer.
func signImage(raw string, espOffset int64, signer secureboot.KeyPair) (err error) {
	esp, err := fatfs.Open(raw, espOffset, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, esp.Close()) }()
	// The patterns only match direct children.
	files, err := image.ListESP(esp, "/EFI/BOOT/BOOT*.EFI", "/EFI/LINUX/*.EFI")
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no boot loader or UKI on the ESP of %s", raw)
	}
	for _, f := range files {
		data, err := esp.ReadFile(f)
		if err != nil {
			return err
		}
		sign := secureboot.Sign
		if strings.HasPrefix(strings.ToUpper(f), "/EFI/LINUX/") {
			sign = signUKI
		}
		if data, err = sign(data, signer); err != nil {
			return fmt.Errorf("sign %s: %w", f, err)
		}
		if err := esp.WriteFile(f, data); err != nil {
			return err
		}
	}
	return nil
}

// signFile signs an EFI binary in place with sign, which is secureboot.Sign or signUKI.
func signFile(file string, signer secureboot.KeyPair, sign func([]byte, secureboot.KeyPair) ([]byte, error)) error {
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if data, err = sign(data, signer); err != nil {
		return fmt.Errorf("sign %s: %w", file, err)
	}
	return atomicfile.Replace(file, data, 0o644)
}

// signUKI signs a UKI for Secure Boot. It first signs the module policy in the UKI's first initrd,
// in place, with the db key as PKCS #7. The kernel verifies that signature with the platform
// keyring. Then it signs the UKI itself. A UKI from an image built without a policy is only signed
// itself. The policy must allow exactly the store that the UKI boots.
func signUKI(data []byte, signer secureboot.KeyPair) ([]byte, error) {
	off, size, ok, err := uki.PolicySlot(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("the UKI's module policy: %w", err)
	}
	if ok {
		if data, err = signPolicy(data, off, size, signer); err != nil {
			return nil, err
		}
	}
	return secureboot.Sign(data, signer)
}

// signPolicy returns a copy of the UKI in which the module policy at off is replaced by its
// signature. A policy that is already signed is signed again from the text in its signature.
func signPolicy(data []byte, off, size int64, signer secureboot.KeyPair) ([]byte, error) {
	signed, text, err := modulepolicy.Trim(data[off : off+size])
	if err != nil {
		return nil, err
	}
	if signed {
		if text, err = secureboot.AttachedContent(text); err != nil {
			return nil, fmt.Errorf("the UKI's signed module policy: %w", err)
		}
	}
	img, err := uki.Read(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	boots, err := img.UsrHash()
	if err != nil {
		return nil, err
	}
	allows, err := modulepolicy.RootHash(text)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(allows, boots) {
		return nil, fmt.Errorf("the module policy allows the store %x, but the UKI boots %x", allows, boots)
	}
	der, err := secureboot.SignAttached(text, signer)
	if err != nil {
		return nil, err
	}
	if int64(len(der)) > size {
		return nil, fmt.Errorf("the signed module policy takes %d bytes, more than the %d its file holds; sign with a shorter certificate", len(der), size)
	}
	out := bytes.Clone(data)
	copy(out[off:], der)
	clear(out[off+int64(len(der)) : off+size])
	return out, nil
}
