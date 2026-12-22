# chalkbuild, which runs no other program. The flake's package and each image's oci output build it
# from the chalkos scope of their nixpkgs, like chalkd. The source only has the packages it imports,
# so that other Go changes do not rebuild the oci outputs.
{
  buildGoProgram,
}:
buildGoProgram {
  pname = "chalkbuild";
  paths = [
    ../../cmd/chalkbuild
    ../../pkg/agefile
    ../../pkg/arch
    ../../pkg/atomicfile
    ../../pkg/chalkbuild
    ../../pkg/cli
    ../../pkg/clientfile
    ../../pkg/config
    ../../pkg/constants
    ../../pkg/fatfs
    ../../pkg/filecopy
    ../../pkg/identity
    ../../pkg/image
    ../../pkg/imagepart
    ../../pkg/imagepull
    ../../pkg/imageref
    ../../pkg/imagesign
    ../../pkg/jsonfile
    ../../pkg/kinddiff
    ../../pkg/modulepolicy
    ../../pkg/networkdschema
    ../../pkg/ociimage
    ../../pkg/pki
    ../../pkg/poll
    ../../pkg/reason
    ../../pkg/repartdef
    ../../pkg/schema
    ../../pkg/secureboot
    ../../pkg/storage
    ../../pkg/storeslot
    ../../pkg/strs
    ../../pkg/tool
    ../../pkg/uki
    ../../pkg/verity
    ../../pkg/version
  ];
}
