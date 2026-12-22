# chalktest-agent of test/fixtures/agent, the service of the chalktest flavor in the test images.
{ buildGoProgram }:
buildGoProgram {
  pname = "chalktest-agent";
  paths = [
    ../../test/fixtures/agent
    ../../pkg/atomicfile
    ../../pkg/nodetrust
    ../../pkg/pki
    ../../pkg/trustlists
  ];
  subPackages = [ "test/fixtures/agent" ];
  postInstall = ''
    mv $out/bin/agent $out/bin/chalktest-agent
  '';
}
