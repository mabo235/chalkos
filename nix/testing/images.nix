# The images the e2e tests boot, and their secrets. The tests' clusters are in
# test/fixtures/clusters, whose cluster files refer to these images' directories.
{ self, pkgs }:
let
  secrets = import ./secrets.nix { inherit pkgs; };
  # Every image has the test image's small partitions and the probe that the tests read. The VM
  # tests boot test, which also has:
  #
  # - the Greeting kind,
  # - the fixture hook program as the chalktest flavor, whose hooks TestUpgrade calls through chalkd,
  # - the flavor's agent,
  # - the loader for TestUpgrade's module from outside the image.
  shared = {
    bootstrapCA = "${secrets}/bootstrap-ca.pem";
    modules = [ ../../modules/testing/test-image.nix ];
  };
  modules = {
    test = [
      ../../modules/testing/agent.nix
      ../../modules/testing/greeting.nix
      ../../modules/testing/hooks.nix
      ../../modules/testing/module-load.nix
    ];
  };
  # The image <base>-<platform> with the modules of modules.<base>.
  image = base: platform: {
    name = "${base}-${platform}";
    inherit platform;
    modules = modules.${base};
  };
  images = self.lib.mkImages (
    shared
    // {
      images = [
        (image "test" "metal")
        (image "test" "kvm")
      ];
    }
  );
  # Another version of a metal image, with the same name and an extra module. A file in /etc and the
  # flavor facts have the version's name, so that each version has a different store and root hash.
  imageAs =
    base: name: extra:
    self.lib.mkImage (
      shared
      // {
        name = "${base}-metal";
        platform = "metal";
        modules =
          shared.modules
          ++ modules.${base}
          ++ [
            {
              environment.etc."chalktest-image".text = name;
              chalkos.flavorFacts.image = name;
            }
            extra
          ];
      }
    );
in
images
// {
  inherit secrets;
  # The images that e2e-upgrade installs after the test image.
  #
  # upgradeImage declares the kind Farewell, which the test image does not have and therefore
  # refuses. The check of its output farewell refuses a Farewell with the message stay, which its
  # schema and chalkctl validate accept.
  #
  # unhealthyImage never becomes healthy, because one of its units fails at every boot. It falls
  # back after one try of 30 seconds.
  upgradeImage = imageAs "test" "upgrade" (
    {
      chalkosLib,
      lib,
      pkgs,
      ...
    }:
    {
      chalkos.kinds.Farewell = {
        group = "greeting.example.org";
        version = "v1alpha1";
        spec.message = lib.mkOption {
          type = lib.types.nonEmptyStr;
          description = "What the node says on leaving.";
        };
      };
      chalkos.outputs.farewell = {
        inputs = [ "Farewell" ];
        render = chalkosLib.render.documents [ "Farewell" ];
        # jq -e fails for a Farewell with the message stay.
        check = chalkosLib.check.each "Farewell/*.json" [
          (lib.getExe pkgs.jq)
          "-e"
          ''.spec.message!="stay"''
          "$FILE"
        ];
      };
    }
  );
  unhealthyImage = imageAs "test" "unhealthy" {
    chalkos.upgrade = {
      bootTries = 1;
      healthTimeout = 30;
    };
    systemd.services.chalktest-broken = {
      description = "Fail, as a broken service does";
      wantedBy = [ "multi-user.target" ];
      serviceConfig = {
        Type = "oneshot";
        ExecStart = "${pkgs.coreutils}/bin/false";
      };
    };
  };
  # The container platform's image for the container test, with the motd module. It has none of the
  # test image's shell scripts, so it is built like a release image.
  containerImage = self.lib.mkImage {
    name = "test-container";
    platform = "container";
    modules = [ ../../modules/testing/motd.nix ];
  };
  # A kernel module for the test image's kernel that is not part of the image.
  outsideModule = import ./outside-module.nix {
    inherit pkgs;
    inherit (images.test-metal.nixos.config.boot.kernelPackages) kernel;
  };
}
