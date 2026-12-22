# Drivers for the Raspberry Pi 4 Model B (experimental), whose UEFI firmware describes the board
# with ACPI tables. The board's installer uses this module too.
{ pkgs, ... }:
let
  drivers = [
    "pcie_brcmstb"
    "xhci_pci"
    "xhci_plat_hcd"
    "uas"
    "usb_storage"
    "sd_mod"
    "mmc_block"
    "sdhci_acpi"
    "sdhci_brcmstb"
    "usbhid"
    "simpledrm"
    # The onboard Ethernet port.
    "genet"
    "broadcom"
    "mdio_bcm_unimac"
    # Wired USB adapters.
    "r8152"
    "ax88179_178a"
    "asix"
    "cdc_ether"
    "cdc_ncm"
    "lan78xx"
  ];
in
{
  assertions = [
    {
      assertion = pkgs.stdenv.hostPlatform.system == "aarch64-linux";
      message = "Raspberry Pi images require system = \"aarch64-linux\"";
    }
  ];
  # Include the drivers in the filtered module tree before the initrd takes its subset.
  chalkos.kernel.extraModules = drivers;
  boot.initrd.availableKernelModules = drivers;
}
