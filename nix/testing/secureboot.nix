# Test-only Secure Boot keys from test/fixtures/secrets/secureboot, and an OVMF variable store with
# these keys enrolled. Never use the keys outside chalklab tests: they are public.
{ pkgs }:
pkgs.runCommand "chalkos-test-secureboot"
  {
    nativeBuildInputs = [ pkgs.python3Packages.virt-firmware ];
    keys = ../../test/fixtures/secrets/secureboot;
  }
  ''
    mkdir -p $out
    cp $keys/{PK,KEK,db}.{key,crt} $out/

    owner=5f0e5ea2-6c1b-4e8e-9d33-1c1f2b0d7a11
    # The owner of the entries that chalkctl secureboot enroll writes, in the same file as chalkctl
    # secureboot new writes it to.
    echo $owner > $out/owner.txt
    virt-fw-vars \
      --input ${pkgs.OVMFFull.fd}/FV/OVMF_VARS.fd \
      --output $out/OVMF_VARS.enrolled.fd \
      --set-pk $owner $out/PK.crt \
      --add-kek $owner $out/KEK.crt \
      --add-db $owner $out/db.crt \
      --secure-boot
    test -s $out/OVMF_VARS.enrolled.fd
  ''
