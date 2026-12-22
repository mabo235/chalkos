# A kernel module for the test image's kernel that is not part of the image. TestUpgrade gives it to
# a node, whose module policy must refuse it.
{ pkgs, kernel }:
pkgs.stdenv.mkDerivation {
  pname = "chalkos-e2e-outside-module";
  version = kernel.modDirVersion;
  src = ../../test/e2e/modules/outside;
  nativeBuildInputs = kernel.moduleBuildDependencies;
  buildPhase = ''
    runHook preBuild
    make -C ${kernel.dev}/lib/modules/${kernel.modDirVersion}/build M=$PWD \
      ${toString kernel.commonMakeFlags} modules
    runHook postBuild
  '';
  installPhase = ''
    runHook preInstall
    install -Dm444 chalkos_e2e_outside.ko $out/chalkos_e2e_outside.ko
    runHook postInstall
  '';
}
