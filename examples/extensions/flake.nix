{
  description = "chalkos extension kinds: a node's rack position and hardware";

  inputs.chalkos.url = "github:chalkos-dev/chalkos/v0.39.0"; # x-release-please-version

  outputs =
    { self, chalkos, ... }:
    let
      # A bare metal image without a flavor. default.nix imports the Rack and Hardware extensions.
      images = chalkos.lib.mkImages {
        # The commit the images are built from. chalkctl shows it next to an image's root hash.
        revision = self.rev or self.dirtyRev or null;
        images = [
          {
            name = "node-metal";
            platform = "metal";
            modules = [ ./. ];
          }
        ];
      };
    in
    {
      # nix build .#node-metal -o images/node-metal builds the image to the path that the cluster
      # files in chalkos.yaml expect.
      packages.x86_64-linux.node-metal = images.node-metal;

      # The image's evaluated NixOS system. Use it to build single outputs, such as the image's
      # schemas: nix build .#nixosConfigurations.node-metal.config.system.build.chalkosSchemas
      nixosConfigurations = chalkos.lib.nixosOf images;

      # nix flake check runs the image's tests, which chalkos.tests declares.
      checks.x86_64-linux = chalkos.lib.testsOf images;
    };
}
