# The functions of the flake's lib that build images:
#
# - mkImage builds one image.
# - mkInstaller builds the installer, which writes an image of any platform to a node's disk.
# - mkImages builds a list of images and the installer.
#
# Their arguments are the options in images-arguments.nix. The images' modules get chalkosLib as a
# module argument. The other functions select images from mkImages's result or map over them, and
# skip the installer.
{
  defaultNixpkgs,
  overlay,
  sbom,
}:
let
  inherit (defaultNixpkgs) lib;
  inherit (import ./refuse.nix { inherit lib; }) refuse;
  arguments = import ./images-arguments.nix;

  # Checks the arguments given to a function against the options of the modules.
  check =
    function: modules: given:
    (lib.evalModules {
      modules = modules ++ [
        {
          _file = "chalkos.lib.${function}";
          config = given;
        }
      ];
      specialArgs = { inherit defaultNixpkgs; };
    }).config;

  # A NixOS system with chalkos's node modules and the given modules, configured by the shared
  # arguments.
  #
  # Every module gets chalkosLib as a module argument. It is built from the lib of the images'
  # nixpkgs, so its option types match the module system that evaluates them. It is a separate
  # argument because nixpkgs reserves lib for its own library.
  nixosSystem =
    function: cfg: modules:
    cfg.nixpkgs.lib.nixosSystem {
      specialArgs =
        if cfg.specialArgs ? chalkosLib then
          throw "${function}: specialArgs.chalkosLib is chalkos's own module argument; give yours another name"
        else
          cfg.specialArgs // { chalkosLib = import ./chalkos.nix { inherit (cfg.nixpkgs) lib; }; };
      modules = [
        ../modules/node
        # Adds chalkos's package scope to the images' nixpkgs. chalkos's programs are then built
        # with chalkos's Go toolchain, whichever nixpkgs the images use. The overlay comes before
        # the images' own overlays, so they can override chalkos's packages with
        # pkgs.chalkos.overrideScope.
        {
          _file = "chalkos.lib.${function}";
          nixpkgs.overlays = lib.mkBefore [ overlay ];
        }
        {
          nixpkgs.hostPlatform = cfg.system;
          chalkos.maintenance.bootstrapCA = cfg.bootstrapCA;
          chalkos.provenance = { inherit (cfg) revision tag; };
        }
      ]
      ++ modules;
    };

  # The modules of chalkos's own platforms. They come before the image's own modules.
  builtinPlatforms = {
    metal = [ ../modules/platforms/metal.nix ];
    raspberry-pi-4 = [ ../modules/platforms/raspberry-pi.nix ];
    kvm = [ ../modules/platforms/kvm.nix ];
    container = [ ../modules/platforms/container.nix ];
  };

  # An image: chalkos's node modules, then its platform's modules, then its own.
  #
  # NixOS merges values by priority, not by module order. To override a plain value of the platform,
  # an image uses lib.mkForce. To override a value that the platform forces, such as the guest
  # agent's ExecStart on kvm, it uses lib.mkOverride with a priority below 50. lib.mkBefore and
  # lib.mkAfter order the entries of a list.
  mkImage =
    given:
    let
      cfg = check "mkImage" [
        arguments.shared
        arguments.image
      ] given;
      system = nixosSystem "mkImage" cfg (
        [
          {
            chalkos.image.name = cfg.name;
            chalkos.platform.name = cfg.platform;
          }
        ]
        ++ builtinPlatforms.${cfg.platform} or [ ]
        ++ cfg.modules
      );
      inherit (system) pkgs;
      image = system.config.system.build.chalkosImage;
    in
    image
    // {
      inherit (cfg) name platform;
      # The image's flavor, or null for a plain image.
      flavor = system.config.chalkos.flavor;
      nixos = system;
      # The image's SPDX 2.3 SBOM, which lists the packages of its system and its kernel. It is
      # built with the image's own nixpkgs.
      #
      # The SBOM's version is the image's tag, or "untagged". Its time is the Unix epoch, so a
      # rebuild writes the same file. A release sets its own values with sbom.override { name; tag;
      # created; }.
      sbom = pkgs.lib.makeOverridable (sbom { inherit pkgs; }).image {
        inherit (cfg) name;
        tag = if cfg.tag != null then cfg.tag else "untagged";
        nixos = system;
      };
      # The image's chalkos.tests. A flake exports them as checks, so that nix flake check runs
      # them.
      tests = system.config.system.build.chalkosTests;
    }
    # The image as an OCI image layout, built with the image's own nixpkgs, like chalkd. chalkbuild
    # oci chooses the format by the platform in metadata.json. The platform sets the inputs in
    # chalkosOCIBuild.
    // {
      oci =
        let
          build = system.config.system.build.chalkosOCIBuild;
          # Check against the original declarations. The check then does not depend on which links
          # the platform puts in the image directory or which files the OCI reader knows.
          contract = lib.concatStrings (
            lib.mapAttrsToList (
              name: path: "--contract-file ${lib.escapeShellArg "${name}=${path}"} "
            ) system.config.chalkos.imageDirectory.contractFiles
          );
          inputs = lib.concatStrings (lib.mapAttrsToList (input: path: "--${input} ${path} ") build.inputs);
        in
        pkgs.runCommand "chalkos-${cfg.name}-oci" {
          nativeBuildInputs = [ pkgs.chalkos.chalkbuild ];
        } "chalkbuild oci ${contract}${inputs}${build.directory} $out";
    }
    # The raw disk of a KVM image as a KubeVirt containerDisk. It is an OCI image layout, built with
    # the image's own nixpkgs.
    // lib.optionalAttrs (cfg.platform == "kvm") {
      containerDisk = pkgs.chalkos.containerDisk {
        inherit image;
        inherit (cfg) name;
        raw = system.config.image.fileName;
        size = system.config.chalkos.disk.systemRegionSize;
      };
    };

  # The installer: a raw image and a hybrid ISO that boot chalkd in maintenance mode.
  mkInstaller =
    given:
    let
      cfg = check "mkInstaller" [
        arguments.shared
        arguments.installer
      ] given;
      installerOf =
        modules:
        let
          system = nixosSystem "mkInstaller" cfg ([ ../modules/installer ] ++ modules ++ cfg.modules);
        in
        system.config.system.build.chalkosInstaller // { nixos = system; };
    in
    installerOf [ ]
    # The Raspberry Pi 4 needs its drivers in the installer and its firmware on the boot medium.
    // lib.optionalAttrs (cfg.system == "aarch64-linux") {
      raspberryPi4 =
        let
          installer = installerOf [ ../modules/platforms/raspberry-pi.nix ];
        in
        installer.nixos.pkgs.chalkos.raspberryPi4Installer installer // { inherit (installer) nixos; };
    };

  # The images of the list, keyed by name, and the installer.
  mkImages =
    given:
    let
      cfg = check "mkImages" [
        arguments.shared
        arguments.images
      ] given;
      shared = {
        inherit (cfg)
          bootstrapCA
          nixpkgs
          revision
          specialArgs
          system
          tag
          ;
      };
      names = map (i: i.name) cfg.images;
      twice = lib.unique (lib.filter (n: lib.count (m: m == n) names > 1) names);
    in
    refuse
      (
        map (n: "mkImages: two images are named ${n}; give each its own name") twice
        ++ lib.optional (lib.elem "installer" names) "mkImages: an image is named installer, which names the installer; give it another name"
      )
      (
        lib.listToAttrs (
          map (
            i:
            lib.nameValuePair i.name (
              mkImage (
                shared
                // {
                  inherit (i) name platform;
                  modules = cfg.modules ++ i.modules;
                }
              )
            )
          ) cfg.images
        )
        // {
          installer = mkInstaller (shared // { inherit (cfg.installer) modules; });
        }
      );

  # Whether x is an image from mkImage. The installer is not.
  isImage = x: x ? platform && x ? nixos;
  imagesOf = lib.filterAttrs (_: isImage);
in
{
  inherit mkImage mkImages mkInstaller;

  # Compares two image directories and checks them against saved config fixtures, which must not
  # contain secrets.
  checkKindContracts =
    {
      pkgs,
      previous,
      candidate,
      examples ? [ ],
      chalkbuild ? pkgs.chalkos.chalkbuild,
    }:
    pkgs.runCommand "chalkos-kind-contracts.json" { nativeBuildInputs = [ chalkbuild ]; } ''
      chalkbuild compare --check --json -- ${
        lib.escapeShellArgs (
          [
            previous
            candidate
          ]
          ++ examples
        )
      } > "$out" || {
        cat "$out" >&2
        exit 1
      }
    '';

  # The images that match every given field. The fields are platform and flavor.
  selectImages =
    selection: images:
    refuse
      (map (k: "selectImages: an image has no field ${k} to select by; select by platform or flavor") (
        lib.attrNames (
          removeAttrs selection [
            "flavor"
            "platform"
          ]
        )
      ))
      (
        lib.filterAttrs (_: i: lib.all (k: i.${k} == selection.${k}) (lib.attrNames selection)) (
          imagesOf images
        )
      );

  # The OCI image layout, the evaluated NixOS system or the tests of each image.
  ociOf = images: lib.mapAttrs (_: i: i.oci) (imagesOf images);
  nixosOf = images: lib.mapAttrs (_: i: i.nixos) (imagesOf images);
  testsOf = images: lib.mapAttrs (_: i: i.tests) (imagesOf images);
}
