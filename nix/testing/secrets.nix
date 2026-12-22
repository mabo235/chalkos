# Test-only secrets of the cluster test, in the format of `chalkctl gen secrets --cluster test
# --plaintext`, and the test Bootstrap CA. They are copied from test/fixtures/secrets, so that every
# build of them, and of the test images with these CAs, is the same. Never use them outside chalklab
# tests: the keys are public.
{ pkgs }:
pkgs.runCommand "chalkos-test-secrets"
  {
    nativeBuildInputs = [ pkgs.jq ];
    secrets = ../../test/fixtures/secrets/test.json;
    bootstrapCA = ../../test/fixtures/secrets/bootstrap-ca.pem;
    bootstrapCAKey = ../../test/fixtures/secrets/bootstrap-ca.key;
  }
  ''
    mkdir -p $out
    cp $secrets $out/test.json
    # The public half in chalkctl's format: the certificates of the cluster CA and the node issuer,
    # current first.
    jq '{version, cluster, ca: ([.ca.current.certificate] + [(.ca.accepted // [])[].certificate]),
      nodeIssuer: ([.nodeIssuer.current.certificate] + [(.nodeIssuer.accepted // [])[].certificate])}' \
      $secrets > $out/test.pub.json
    # The Bootstrap CAs in the test images. The first is the cluster CA, so that the admin
    # certificate of the secrets can install them. The second is a separate Bootstrap CA, so that a
    # test can install with one of its bootstrap clients. Its certificate and key are
    # test-bootstrap-ca.pem and .key.
    jq -j .ca.current.certificate $secrets > $out/bootstrap-ca.pem
    cat $bootstrapCA >> $out/bootstrap-ca.pem
    cp $bootstrapCA $out/test-bootstrap-ca.pem
    cp $bootstrapCAKey $out/test-bootstrap-ca.key
  ''
