package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/esp"
	"github.com/chalkos-dev/chalkos/pkg/storage"
	"github.com/chalkos-dev/chalkos/pkg/storage/gpt"
	"github.com/chalkos-dev/chalkos/pkg/storage/hostops"
	"github.com/chalkos-dev/chalkos/pkg/upgrade"
)

// writeUKI writes the image's UKI to the ESP with the same checks as an upgrade. Then it receives
// and checks the boot loader. It returns the boot loader and the NixOS system that the UKI boots.
// The UKI becomes the image's first generation. It has no tries counter, because the first boot has
// nothing to fall back to.
func (i *Installer) writeUKI(ctx context.Context, espPart gpt.Partition, h upgrade.Header, parts io.Reader) (loader []byte, system string, err error) {
	err = i.withESP(ctx, espPart, func(dir string) error {
		if err := i.change("write the UKI"); err != nil {
			return err
		}
		tmp, err := esp.Temporary(dir, h.RootHash)
		if err != nil {
			return err
		}
		// UKIs of an earlier install are only removed after the new one is written. Only a
		// half-written UKI of the same image is replaced by the new one, so only this frees space
		// for it.
		space, err := esp.SpaceOf(dir)
		if err != nil {
			return err
		}
		if err := esp.Fits(dir, space, h.UKI.Size, []string{filepath.Base(tmp)}); err != nil {
			return err
		}
		if loader, err = i.receiveUKI(tmp, h, parts); err == nil {
			system, err = upgrade.UKISystem(tmp)
		}
		if err != nil {
			if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				log.Printf("remove %s: %v", tmp, rerr)
			}
			return err
		}
		name := esp.EntryName(h.ImageID, 1)
		if err := i.removeOtherUKIs(dir, name, tmp); err != nil {
			return err
		}
		return esp.Name(dir, tmp, name, i.Change)
	})
	return loader, system, err
}

// removeOtherUKIs removes every UKI except keep and tmp from the ESP mounted at dir, including
// half-written and staged ones. The installer owns this ESP. A UKI from an earlier attempt could
// boot before keep if it has a higher generation or an image ID that systemd-boot sorts first. A
// staged image would boot without a config slot from the new install.
func (i *Installer) removeOtherUKIs(dir, keep, tmp string) error {
	remove, err := esp.Unnamed(dir, tmp)
	if err != nil {
		return err
	}
	entries, err := esp.Entries(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.File != keep {
			remove = append(remove, e.File)
		}
	}
	return esp.Remove(dir, remove, i.Change)
}

func (i *Installer) receiveUKI(tmp string, h upgrade.Header, parts io.Reader) ([]byte, error) {
	if _, err := upgrade.ReceiveUKI(tmp, h, parts, i.EFIVars); err != nil {
		return nil, err
	}
	return i.receiveBootLoader(h, parts)
}

// receiveBootLoader receives the boot loader, the last part of the image. It checks the SHA-256,
// the architecture and, if Secure Boot is enforced, the signature.
func (i *Installer) receiveBootLoader(h upgrade.Header, parts io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	buf.Grow(int(h.BootLoader.Size))
	if err := h.BootLoader.Receive(&buf, parts, "boot loader"); err != nil {
		return nil, err
	}
	if err := upgrade.ExpectEnd(parts, "boot loader"); err != nil {
		return nil, err
	}
	loader := buf.Bytes()
	if err := upgrade.CheckArchitecture(bytes.NewReader(loader), h, "boot loader"); err != nil {
		return nil, err
	}
	if err := upgrade.CheckSecureBoot(bytes.NewReader(loader), h.BootLoader.Size, i.EFIVars, "boot loader"); err != nil {
		return nil, err
	}
	return loader, nil
}

// writeBootLoader writes any board firmware and then the boot loader, at the ESP's removable-media
// path. The firmware is written in a separate mount and checked after it is on the disk. If the
// copy is interrupted or damaged, there is no boot loader and the target does not boot.
func (i *Installer) writeBootLoader(ctx context.Context, espPart gpt.Partition, loader []byte, firmware []firmwareFile) error {
	if len(firmware) > 0 {
		if err := i.withESP(ctx, espPart, func(dir string) error { return i.writeFirmware(dir, firmware) }); err != nil {
			return fmt.Errorf("install Raspberry Pi firmware on the ESP: %w", err)
		}
	}
	return i.withESP(ctx, espPart, func(dir string) error {
		if err := checkFirmware(dir, firmware); err != nil {
			return fmt.Errorf("check Raspberry Pi firmware on the ESP: %w", err)
		}
		path := i.loaderFile(dir)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := i.change("write the boot loader"); err != nil {
			return err
		}
		tmp := filepath.Join(filepath.Dir(path), ".boot-loader.tmp")
		if err := writeSynced(tmp, loader); err != nil {
			return fmt.Errorf("write the boot loader to the ESP: %w", err)
		}
		if err := i.change("name the boot loader"); err != nil {
			return err
		}
		if err := os.Rename(tmp, path); err != nil {
			return fmt.Errorf("write the boot loader to the ESP: %w", err)
		}
		return nil
	})
}

// writeSynced writes a file and syncs it.
func writeSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// findESP finds the disk's ESP.
func (i *Installer) findESP(ctx context.Context, disk storage.BlockDisk) (gpt.Partition, error) {
	table, err := i.readTable(ctx, disk.Device)
	if err != nil {
		return gpt.Partition{}, err
	}
	return table.findType(gpt.TypeESP)
}

// withESP mounts the target's ESP in the install's own directory, which nothing else uses, and
// calls use with that directory. Afterwards it flushes the file system and unmounts it.
func (i *Installer) withESP(ctx context.Context, espPart gpt.Partition, use func(dir string) error) (err error) {
	dir := filepath.Join(i.WorkDir, "esp")
	if err := i.releaseESP(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := i.Ops.Mount(ctx, espPart.Node, dir, "vfat", "umask=0077"); err != nil {
		return fmt.Errorf("mount the ESP: %w", err)
	}
	defer func() {
		serr := esp.Sync(dir)
		if uerr := i.Ops.Unmount(ctx, dir); uerr != nil && serr == nil {
			serr = fmt.Errorf("unmount the ESP: %w", uerr)
		}
		if err == nil {
			err = serr
		}
	}()
	return use(dir)
}

// releaseESP unmounts the target's ESP if a crashed chalkd left it mounted. The target would
// otherwise still be in use.
func (i *Installer) releaseESP(ctx context.Context) error {
	return hostops.Release(ctx, i.Ops, "the ESP", filepath.Join(i.WorkDir, "esp"), "", nil)
}

// removeBootLoader removes the boot loader from the ESP.
func (i *Installer) removeBootLoader(ctx context.Context, espPart gpt.Partition) error {
	return i.withESP(ctx, espPart, func(dir string) error {
		path := i.loaderFile(dir)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if err := i.change("remove the boot loader"); err != nil {
			return err
		}
		return os.Remove(path)
	})
}

// loaderFile returns the path of the boot loader on the ESP mounted at dir.
func (i *Installer) loaderFile(dir string) string {
	return filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(strings.TrimPrefix(i.loader(), `\`), `\`, "/")))
}

// randomizeESP gives the ESP a random partition UUID. systemd-boot reports this UUID as the boot
// partition, so no other disk with the same image may have it.
func (i *Installer) randomizeESP(ctx context.Context, disk storage.BlockDisk) error {
	espPart, err := i.findESP(ctx, disk)
	if err != nil {
		return err
	}
	if _, err := i.sfdisk(disk.Device).Exec(ctx, "--part-uuid", disk.Device, strconv.Itoa(espPart.Number), gpt.NewUUID()); err != nil {
		return fmt.Errorf("set the ESP's partition UUID: %w", err)
	}
	return nil
}

// loader returns the path of the image's systemd-boot on the ESP, as used in the UEFI boot entry.
// This is the removable-media path for the architecture. It is empty for an architecture without
// chalkos images.
func (i *Installer) loader() string {
	a, ok := arch.ByName(i.Architecture)
	if !ok {
		return ""
	}
	return `\EFI\BOOT\` + a.BootLoader
}
