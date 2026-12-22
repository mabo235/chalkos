---
title: "Boot a Raspberry Pi 4"
description: "Install the experimental arm64 image on a Pi 4's microSD card and test standalone boot"
---

# Boot a Raspberry Pi 4

The experimental `raspberry-pi-4` platform boots a Pi 4B through UEFI. The installer
starts on a temporary USB stick. It writes the node image and the board's boot files to
the microSD card. The Pi can then start without the installer.

Installation, standalone boot and reboot were tested by hand on a Pi 4B. The Raspberry Pi 5 is
not supported, because its UEFI firmware is no longer maintained.

!!! warning "Fewer protections than other platforms"

    A Pi 4 has no TPM of its own, so this guide turns disk encryption off. Anyone with the disk can
    read the node's keys and data. The board also loads its firmware and UEFI settings from that
    disk without verifying them, so anyone who can write to it can turn Secure Boot off. Do not
    store secrets on the node that you also use elsewhere.

Use wired Ethernet, a display and a keyboard for the first boot. Allow at least 1 GiB
for the installer and 16 GiB for the system disk. Writing the installer erases its
destination. Installation takes the whole system disk.

## Build the images

Use a checkout of chalkos and a native `aarch64-linux` builder. The workstation that
runs chalkctl can be x86-64. In the checkout run

```sh
nix build --no-link -L .#checks.aarch64-linux.raspberry-pi
nix build -o pi4-installer .#packages.aarch64-linux.raspberry-pi-4-installer
mkdir -p images
nix build -o images/raspberry-pi-4 .#packages.aarch64-linux.raspberry-pi-4
```

The check compares each disk's GPT to the partition report and verifies the arm64
EFI binaries and the store against its hash tree. It compares the installer's firmware
with the pinned release. It also checks the node image's A/B partition definitions and
the default TPM policy.

Use `raspberry-pi-4-installer`, not `installer`: a Pi 4 does not start from the generic arm64
installer, which lacks the board's drivers and firmware.

For [your own image flake](first-image.md), pass `system = "aarch64-linux";` to
`chalkos.lib.mkImages` and set the image's `platform` to `raspberry-pi-4`. The Pi 4
installer is an attribute of the installer:

```nix
packages.aarch64-linux.raspberry-pi-4-installer = images.installer.raspberryPi4;
```

The generic builds are unsigned and accept any maintenance client. Use an isolated
test network. For a deployment, [set a Bootstrap CA](../operate/bootstrap-ca.md)
and [sign the images](sign-images.md) for machines enforcing Secure Boot.

## Write the installer

Write `pi4-installer/chalkos-raspberry-pi-4-installer.raw` to the USB stick. Use the custom image
option in Raspberry Pi Imager and verify the write. Its file dialog shows a `.raw` file only
under all files. Keep the node's entire
image directory on the workstation. The installer leaves the Pi's EEPROM unchanged.

## Firmware { #firmware }

Most arm64 machines have UEFI in a chip on the board. A Pi 4 loads it from the disk it
boots from, so its installer carries seven files of
[Pi Firmware Task Force v1.54-rc](https://github.com/pftf/RPi4/releases/tag/v1.54-rc).
The build fetches the release by its hash. The files are third-party binaries under
licences of their own. The boot files of Broadcom are not free software and may only be
used with a Raspberry Pi. `PIBOOT/README.txt` on the installer's EFI system partition
(ESP) lists each file's licence and source, and `PIBOOT/licences` holds the licence texts.

The files at the root of the ESP start UEFI. `PIBOOT` holds a pristine copy because UEFI
can save settings in `RPI_EFI.fd`. Before changing the system disk, the installer
verifies the required files for the node's platform against their sizes and SHA-256
hashes. It copies only those files to the target ESP, mounts the ESP again and compares
what the disk stored before enabling the node's boot loader.

To change the release, update `nix/packages/raspberry-pi-4-firmware.nix` and the pins in
`pkg/install/raspberrypi.go`, then rebuild the installer. The test
`TestPiFirmwarePackage` compares the two.

## Boot and install

Set the [EEPROM boot order](https://www.raspberrypi.com/documentation/computers/raspberry-pi.html#BOOT_ORDER)
to try the installer before the system disk and include both devices. Connect
both with the power off. Power on and press Esc at the firmware logo.

UEFI has a boot order of its own and tries the microSD card first. If the card already
holds a system that UEFI can start, such as an earlier install, choose the USB stick under
Boot Manager in the UEFI setup. Otherwise the Pi starts the old system. Loading a system
from the microSD card can take several minutes, in which the screen stays at the firmware
logo.

Use ACPI and the default 3 GiB limit for the first test. Try the onboard Ethernet port,
then a wired USB adapter if necessary.

Boot the installer. Follow [Install a node](../operate/install.md) to verify the
maintenance fingerprint, select the target and install with chalkctl.
Set the fleet image's `source.directory` to the complete folder
`images/raspberry-pi-4`, or to the signed image's folder where Secure Boot is
enforced. Identify the whole target by serial or a verified
device path. Never select the installer marked `boot`. The microSD device number
varies between machines.

On a test board without a TPM, explicitly disable encryption in `SystemDisk`.
Omitting `encryption` keeps the TPM requirement. Anyone with the unencrypted
disk can read the node's keys and data.

```yaml
apiVersion: storage.chalkos.dev/v1alpha1
kind: SystemDisk
metadata: {name: system}
spec:
  disk: {serial: "REPLACE_WITH_TARGET_SERIAL"}
  encryption: {mode: none, fallback: none}
```

Wait until chalkctl reports `is installed and reboots`. At the restart enter
UEFI setup with Esc and power off there. Remove the installer and power on.
Check the UEFI settings on the new disk. The fallback loader is
`EFI/BOOT/BOOTAA64.EFI`.

## Verify standalone boot

Check that the console shows normal mode. Use `chalkctl status` to verify the
platform, the image root hash and the mount of VAR. Use `chalkctl disks <node>` to
confirm that the installed disk is marked `boot`. Reboot with `chalkctl node reboot <node>`
and check the same values again.

To test [upgrade and rollback](../operate/upgrade.md), use a second image of the
same platform with a different root hash. Verify the new image and the previous
image after the upgrade, then roll back and check the original image and config.
Record the board revision, EEPROM version, UEFI release, disk and Ethernet adapter
with the results. A generic arm64 UEFI VM cannot exercise the Pi's boot firmware
or its controllers.
