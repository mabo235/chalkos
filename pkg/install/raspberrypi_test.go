package install

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiFirmwareSelection(t *testing.T) {
	i := &Installer{Architecture: "arm64", BootESP: t.TempDir()}
	write(t, filepath.Join(i.BootESP, "RPI_EFI.fd"), "running firmware")
	if files, err := i.piFirmware("metal"); err != nil || len(files) != 0 {
		t.Fatalf("unexpected firmware on metal: %v, %v", files, err)
	}
	if _, err := i.piFirmware("raspberry-pi-4"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("without PIBOOT: %v", err)
	}
	write(t, filepath.Join(i.BootESP, "PIBOOT", "RPI_EFI.fd"), "another release")
	if _, err := i.piFirmware("raspberry-pi-4"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("accepted firmware of another release: %v", err)
	}
}

// The firmware package goes to PIBOOT on the Pi 4 installer, so it must hold what the pins name.
func TestPiFirmwarePackage(t *testing.T) {
	dir := os.Getenv("CHALKOS_TEST_PI4_FIRMWARE")
	if dir == "" {
		t.Skip("CHALKOS_TEST_PI4_FIRMWARE not set")
	}
	i := &Installer{Architecture: "arm64", BootESP: t.TempDir()}
	if err := os.CopyFS(filepath.Join(i.BootESP, "PIBOOT"), os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	files, err := i.piFirmware("raspberry-pi-4")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(piFirmwarePins["raspberry-pi-4"]) {
		t.Errorf("got %d firmware files, want %d", len(files), len(piFirmwarePins["raspberry-pi-4"]))
	}
}

func TestPiFirmwareRetry(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	root, err := os.OpenRoot(src)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var pins []firmwarePin
	for _, name := range []string{"RPI_EFI.fd", "overlays/test.dtbo", "config.txt"} {
		write(t, filepath.Join(src, name), name)
		pins = append(pins, firmwarePin{name, int64(len(name)), fmt.Sprintf("%x", sha256.Sum256([]byte(name)))})
	}
	write(t, filepath.Join(src, "EFI/BOOT/BOOTAA64.EFI"), "installer")
	write(t, filepath.Join(dst, "EFI/Linux/chalkos_1.efi"), "node")
	write(t, filepath.Join(src, "config.txt"), "bad config")
	if _, err := readFirmware(root, pins); err == nil || !strings.Contains(err.Error(), "config.txt") {
		t.Fatalf("expected a checksum error for same-size corruption, got %v", err)
	}
	write(t, filepath.Join(src, "config.txt"), "config.txt")
	files, err := readFirmware(root, pins)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "config.txt"), "changed after preflight")
	stop := errors.New("stop")
	i := &Installer{Change: func(what string) error {
		if strings.Contains(what, "overlays/") {
			return stop
		}
		return nil
	}}
	if err := i.writeFirmware(dst, files); !errors.Is(err, stop) {
		t.Fatalf("interrupted copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "config.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config.txt published early: %v", err)
	}
	write(t, filepath.Join(dst, ".pi-firmware.tmp"), "partial")
	i.Change = nil
	if err := i.writeFirmware(dst, files); err != nil {
		t.Fatal(err)
	}
	for _, pin := range pins {
		if got, err := os.ReadFile(filepath.Join(dst, pin.name)); err != nil || string(got) != pin.name {
			t.Errorf("%s after retry: %q, %v", pin.name, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "EFI/BOOT/BOOTAA64.EFI")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected installer loader: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "EFI/Linux/chalkos_1.efi")); err != nil || string(got) != "node" {
		t.Errorf("node UKI: %q, %v", got, err)
	}
}

// A firmware failure must leave the loader absent even when STATE and the UKI
// have already been written. A retry can then finish on the same ESP.
func TestPiFirmwareBeforeBootLoader(t *testing.T) {
	l := newPartsLab(t)
	img := newPartsImage(t, "firmware")
	l.stopAt(img, "write the boot loader")
	l.i.Architecture = "arm64"
	esp := l.table()[1]
	const loader = "EFI/BOOT/BOOTAA64.EFI"
	files := []firmwareFile{{"RPI_EFI.fd", []byte("firmware")}, {"config.txt", []byte("config")}}
	l.i.Change = func(what string) error {
		if what == "write Raspberry Pi firmware config.txt" {
			return errStop
		}
		return nil
	}
	if err := l.i.writeBootLoader(t.Context(), esp, img.BootLoader, files); !errors.Is(err, errStop) {
		t.Fatalf("interrupted firmware install: %v", err)
	}
	if l.file(loader) != nil || l.file("config.txt") != nil || l.installed() {
		t.Fatal("interrupted firmware install enabled boot or marked the node installed")
	}
	l.i.Change = nil
	if err := l.i.writeBootLoader(t.Context(), esp, img.BootLoader, files); err != nil {
		t.Fatal(err)
	}
	if string(l.file("config.txt")) != "config" || string(l.file(loader)) != string(img.BootLoader) {
		t.Fatal("retry did not publish the firmware configuration and arm64 loader")
	}
}

// A worn or counterfeit card can acknowledge a write and store something else. The page cache
// hides that until the ESP is unmounted, so the check must read a fresh mount.
func TestPiFirmwareCheckReadsTheDisk(t *testing.T) {
	l := newPartsLab(t)
	img := newPartsImage(t, "firmware")
	l.stopAt(img, "write the boot loader")
	l.i.Architecture = "arm64"
	esp := l.table()[1]
	const loader = "EFI/BOOT/BOOTAA64.EFI"
	files := []firmwareFile{{"RPI_EFI.fd", []byte("firmware")}, {"config.txt", []byte("config")}}
	l.r.host.OnUnmount = func(target string) error {
		if l.file("RPI_EFI.fd") != nil {
			write(t, filepath.Join(l.esp(), "RPI_EFI.fd"), "damaged!")
		}
		return l.umount(target)
	}
	err := l.i.writeBootLoader(t.Context(), esp, img.BootLoader, files)
	if err == nil || !strings.Contains(err.Error(), "firmware verification failed for RPI_EFI.fd") {
		t.Errorf("install on a disk that damages the firmware: %v", err)
	}
	if l.file(loader) != nil {
		t.Error("damaged firmware got a boot loader")
	}
	l.r.host.OnUnmount = l.umount
	if err := l.i.writeBootLoader(t.Context(), esp, img.BootLoader, files); err != nil {
		t.Fatal(err)
	}
	if string(l.file("RPI_EFI.fd")) != "firmware" || string(l.file(loader)) != string(img.BootLoader) {
		t.Error("retry did not repair the firmware and write the boot loader")
	}
}
