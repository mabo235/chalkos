# chalklab with the tools a lab needs: QEMU, OVMF with Secure Boot, swtpm, the switch, socat for
# guest forwards, virt-fw-vars, which enrols the lab's keys, and chalkctl. It is a separate package
# to keep the tools out of chalkctl's closure. QEMU is the headless one from the binary cache.
# chalklab denies it io_uring, because QEMU's main loop then loses TPM emulator commands.
{
  OVMFFull,
  buildGoProgram,
  chalkctl,
  lib,
  makeWrapper,
  python3Packages,
  qemu_test,
  socat,
  swtpm,
  treeGoPaths,
  vde2,
}:
buildGoProgram {
  pname = "chalklab";
  paths = treeGoPaths;
  nativeBuildInputs = [ makeWrapper ];
  postFixup = ''
    wrapProgram $out/bin/chalklab --prefix PATH : ${
      lib.makeBinPath [
        qemu_test
        swtpm
        vde2
        socat
        python3Packages.virt-firmware
        chalkctl
      ]
    } \
      --set-default CHALKLAB_OVMF_CODE ${OVMFFull.fd}/FV/OVMF_CODE.fd \
      --set-default CHALKLAB_OVMF_VARS ${OVMFFull.fd}/FV/OVMF_VARS.fd
  '';
}
