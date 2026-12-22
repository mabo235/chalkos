# veritysize, with which the image-size check measures an image's store and hash tree like package
# verity does.
{ buildGoProgram }:
buildGoProgram {
  pname = "veritysize";
  paths = [
    ../../test/veritysize
    ../../pkg/verity
  ];
  subPackages = [ "test/veritysize" ];
}
