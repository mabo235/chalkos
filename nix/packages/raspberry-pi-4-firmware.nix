# The files a Raspberry Pi 4 Model B needs to start UEFI, from a release of the Pi Firmware Task
# Force. The package has their licences and a README with their sources. It leaves out the release's
# other files, such as the Wi-Fi firmware.
#
# pkg/install/raspberrypi.go pins the same files, and its test TestPiFirmwarePackage compares this
# package with the pins.
{
  fetchurl,
  lib,
  runCommand,
  unzip,
  writeText,
}:
let
  version = "1.54-rc";
  # The commits the release was built from. firmware is the commit of raspberrypi/firmware for the
  # boot files and overlays, and deviceTree an older one for the device tree. The others are the
  # release's EDK2 submodules.
  firmware = "91b6aa582cc560cc1553219377a109c90adfedfa";
  deviceTree = "b49983637106e5fb33e2ae60d8c15a53187541e4";
  edk2 = "6bee033c69e2c4050cb65c378d282b8f23ca0a36";
  edk2Platforms = "4db2845d14425599238be86b8a73d288f7c0b4a6";
  edk2NonOsi = "7ac12d81e02b323bffdf1ef3c188ea33c2185c91";
  release = fetchurl {
    url = "https://github.com/pftf/RPi4/releases/download/v${version}/RPi4_UEFI_Firmware_v${version}.zip";
    hash = "sha256-MyQ+zAEgoHHrV8QkJXDbzbOLAgNE+WGJvWfN7zlOYFc=";
  };
  files = [
    "RPI_EFI.fd"
    "bcm2711-rpi-4-b.dtb"
    "config.txt"
    "fixup4.dat"
    "overlays/miniuart-bt.dtbo"
    "overlays/upstream-pi4.dtbo"
    "start4.elf"
  ];
  licences = {
    "LICENCE.broadcom" = fetchurl {
      url = "https://raw.githubusercontent.com/raspberrypi/firmware/${firmware}/boot/LICENCE.broadcom";
      hash = "sha256-xyg/9R+GPZOidcZuO0ywgCGl3U2MHnrMR9hy++UtPWs=";
    };
    "COPYING.linux" = fetchurl {
      url = "https://raw.githubusercontent.com/raspberrypi/firmware/${firmware}/boot/COPYING.linux";
      hash = "sha256-r4BnMClHwB/Z7ucr76VMfj74pI/s3n/XEnfyKQsr8Pc=";
    };
    "LICENCE.pftf" = fetchurl {
      url = "https://raw.githubusercontent.com/pftf/RPi4/v${version}/License.txt";
      hash = "sha256-9cj3j1H5zPNuTkzaTZ1wyze4FhFF6wQ06YPOkcPBcIc=";
    };
    "LICENCE.edk2" = fetchurl {
      url = "https://raw.githubusercontent.com/tianocore/edk2/${edk2}/License.txt";
      hash = "sha256-UM4gyc/bDhnuNP4KUfwK/pYfdDaXsGg1mrL4YrSU34A=";
    };
    "LICENCE.tf-a" = fetchurl {
      url = "https://raw.githubusercontent.com/tianocore/edk2-non-osi/${edk2NonOsi}/Platform/RaspberryPi/RPi4/TrustedFirmware/License.txt";
      hash = "sha256-Ckib6Y36s/LLI7PwS5ZdywWV1/Y3QVNbeBv4VmRMxvg=";
    };
  };
  readme = writeText "raspberry-pi-4-firmware-readme" ''
    Boot firmware for the Raspberry Pi 4 Model B

    The files come unchanged from the release v${version} of the Pi Firmware Task Force:
    https://github.com/pftf/RPi4/releases/tag/v${version}

    They are not part of chalkos. Each has its own licence, in the directory licences:

    start4.elf, fixup4.dat
      LICENCE.broadcom. For use with a Raspberry Pi device only.
      https://github.com/raspberrypi/firmware/tree/${firmware}/boot

    bcm2711-rpi-4-b.dtb
      GPL-2.0, COPYING.linux.
      https://github.com/raspberrypi/firmware/tree/${deviceTree}/boot
      Built from the Linux source
      https://github.com/raspberrypi/linux/tree/4ce59edc8d949410d322873b35767e95a5ce5822

    overlays/miniuart-bt.dtbo, overlays/upstream-pi4.dtbo
      GPL-2.0, COPYING.linux.
      https://github.com/raspberrypi/firmware/tree/${firmware}/boot/overlays
      Built from the Linux source
      https://github.com/raspberrypi/linux/tree/ef71464298cd2dd89f6d190c08e812296240281e

    RPI_EFI.fd
      BSD-2-Clause-Patent, LICENCE.edk2, with Trusted Firmware-A under BSD-3-Clause,
      LICENCE.tf-a. EDK2 names the licences of the libraries it includes. Built from
      https://github.com/tianocore/edk2/tree/${edk2}
      https://github.com/tianocore/edk2-platforms/tree/${edk2Platforms}
      https://github.com/tianocore/edk2-non-osi/tree/${edk2NonOsi}

    config.txt
      BSD-2-Clause-Patent, LICENCE.pftf.
      https://github.com/pftf/RPi4/tree/v${version}
  '';
in
runCommand "raspberry-pi-4-firmware-${version}"
  {
    nativeBuildInputs = [ unzip ];
    passthru = { inherit files; };
    meta = {
      description = "UEFI boot firmware of the Raspberry Pi 4 Model B";
      homepage = "https://github.com/pftf/RPi4";
      license = with lib.licenses; [
        bsd2Patent
        bsd3
        gpl2Only
        unfreeRedistributableFirmware
      ];
      sourceProvenance = [ lib.sourceTypes.binaryFirmware ];
    };
  }
  ''
    unzip -q ${release} -d release
    for file in ${lib.escapeShellArgs files}; do
      install -Dm444 "release/$file" "$out/$file"
    done
    install -Dm444 ${readme} $out/README.txt
    ${lib.concatStrings (
      lib.mapAttrsToList (name: text: ''
        install -Dm444 ${text} $out/licences/${name}
      '') licences
    )}
  ''
