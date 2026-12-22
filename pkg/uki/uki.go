// Package uki reads the os-release and the command line of the image from a unified kernel image.
// It also reads the architecture of an EFI binary.
package uki

import (
	"bufio"
	"debug/pe"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Image is the content of a UKI's sections: the os-release of the image and the kernel command
// line.
type Image struct {
	OSRelease map[string]string
	Cmdline   string
}

// Read reads a UKI's .osrel and .cmdline sections.
func Read(r io.ReaderAt) (Image, error) {
	f, err := pe.NewFile(r)
	if err != nil {
		return Image{}, fmt.Errorf("not a UKI: %w", err)
	}
	defer f.Close()
	osrel, err := section(f, ".osrel")
	if err != nil {
		return Image{}, err
	}
	cmdline, err := section(f, ".cmdline")
	if err != nil {
		return Image{}, err
	}
	return Image{OSRelease: ParseOSRelease(osrel), Cmdline: strings.TrimSpace(cmdline)}, nil
}

// maxSection limits the size of a section that Read accepts. The os-release and the command line
// are much smaller.
const maxSection = 1 << 20

// section returns the content of a section as systemd-stub reads it. This is the raw data up to the
// section's virtual size, without the zeros that pad it.
func section(f *pe.File, name string) (string, error) {
	s := f.Section(name)
	if s == nil {
		return "", fmt.Errorf("the UKI has no %s section", name)
	}
	size := min(s.VirtualSize, s.Size)
	if size > maxSection {
		return "", fmt.Errorf("the UKI's %s section has %d bytes", name, size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(s.Open(), b); err != nil {
		return "", fmt.Errorf("read the UKI's %s section: %w", name, err)
	}
	return strings.TrimRight(string(b), "\x00"), nil
}

// ParseOSRelease reads os-release lines of the form KEY=value. The value may be quoted.
func ParseOSRelease(text string) map[string]string {
	values := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			values[k] = unquote(v)
		}
	}
	return values
}

func unquote(v string) string {
	if len(v) < 2 || v[0] != '"' && v[0] != '\'' || v[len(v)-1] != v[0] {
		return v
	}
	v = v[1 : len(v)-1]
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		if v[i] == '\\' && i+1 < len(v) {
			i++
		}
		b.WriteByte(v[i])
	}
	return b.String()
}

// ID returns IMAGE_ID from the image's os-release.
func (i Image) ID() string { return i.OSRelease["IMAGE_ID"] }

// Name returns CHALKOS_IMAGE from the image's os-release.
func (i Image) Name() string { return i.OSRelease["CHALKOS_IMAGE"] }

// Platform returns CHALKOS_PLATFORM from the image's os-release.
func (i Image) Platform() string { return i.OSRelease["CHALKOS_PLATFORM"] }

// BootTries returns CHALKOS_BOOT_TRIES from the image's os-release.
func (i Image) BootTries() string { return i.OSRelease["CHALKOS_BOOT_TRIES"] }

// UsrHash returns the verity root hash of the store that the UKI boots, from usrhash= on its
// command line.
func (i Image) UsrHash() ([]byte, error) {
	return UsrHash(i.Cmdline)
}

// CheckImageVersion returns an error unless the UKI's os-release has an empty IMAGE_VERSION.
// systemd-boot sorts an image's entries by IMAGE_VERSION, or by VERSION if that is missing, before
// it looks at their IDs. Only with an empty IMAGE_VERSION does it sort them by the generation in
// their names.
func (i Image) CheckImageVersion() error {
	switch v, ok := i.OSRelease["IMAGE_VERSION"]; {
	case !ok:
		return errors.New("the UKI's os-release has no IMAGE_VERSION, so systemd-boot would order its entry by VERSION before its generation; build the image with chalkos's modules, which set it empty")
	case v != "":
		return fmt.Errorf("the UKI's os-release sets IMAGE_VERSION to %q, which systemd-boot would order its entry by before its generation; build the image without system.image.version", v)
	}
	return nil
}

// UsrHash returns the verity root hash in usrhash= on a kernel command line. systemd derives the
// UUIDs of the store's partitions from this hash.
func UsrHash(cmdline string) ([]byte, error) {
	var found []string
	for _, arg := range strings.Fields(cmdline) {
		if v, ok := strings.CutPrefix(arg, "usrhash="); ok {
			found = append(found, v)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("the command line has %d usrhash= arguments, want one", len(found))
	}
	hash, err := hex.DecodeString(found[0])
	if err != nil || len(hash) != 32 {
		return nil, errors.New("usrhash= is not a SHA-256 root hash")
	}
	return hash, nil
}
