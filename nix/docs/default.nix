# The documentation site, built with Zensical from zensical.toml and docs/, and the reference pages
# generated from the code. The flake's source only has tracked files, so docs/superpowers, which git
# ignores, is not on the site.
{
  pkgs,
  self,
  fixtures,
}:
let
  inherit (pkgs) lib;
  # The example files that the pages include as snippets, by directory.
  snippets = {
    "pkg/sdk" = [ "example_test.go" ];
    "pkg/sdk/sim/testdata" = [
      "blocked.yaml"
      "ready-pause.golden"
      "upgrade.golden"
    ];
    "pkg/sdk/sim/testdata/acmedb" = [ "orchestration.json" ];
    "pkg/hook/runner" = [ "runner.go" ];
    "pkg/storage" = [ "disks.go" ];
    "pkg/trustlists" = [ "trustlists.go" ];
    "pkg/upgrade" = [ "lab_test.go" ];
    "nix/testing" = [ "fixtures.nix" ];
    "examples/extensions" = [
      "chalkos.yaml"
      "rack.nix"
      "hardware.nix"
      "hardware.env.tmpl"
      "hardware-examples"
      "nodes"
      "tests"
    ];
  };
  # The site's files, the snippets, and SECURITY.md, which the security page includes.
  src = lib.fileset.toSource {
    root = ../../.;
    fileset = lib.fileset.unions (
      [
        ../../zensical.toml
        ../../docs
        ../../SECURITY.md
      ]
      ++ lib.concatLists (lib.mapAttrsToList (dir: map (path: ../../. + "/${dir}/${path}")) snippets)
    );
  };
  # The Go files of cmd/ and pkg/. The page of packages and programs must list their directories.
  goSources = lib.fileset.toSource {
    root = ../../.;
    fileset = lib.fileset.unions (
      map (lib.fileset.fileFilter (f: f.hasExt "go")) [
        ../../cmd
        ../../pkg
      ]
    );
  };
  # The index pages. docgen fills their regions of cards from the front matter of the listed pages.
  indexPages = [
    "get-started/index.md"
    "operate/index.md"
    "build/index.md"
    "how-it-works/index.md"
    "reference/index.md"
    "contribute/index.md"
    "contribute/internals/index.md"
  ];

  # The pages and files that docgen writes, by their paths in the repository.
  generatedPaths = [
    "docs/reference/cli"
    "docs/reference/kinds.md"
    "docs/reference/mkimages.md"
    "docs/reference/image-options.md"
    "docs/reference/extension-api.md"
    "docs/reference/builtins.md"
    "docs/reference/api.md"
    "docs/includes/abbreviations.md"
    "docs/how-it-works/course/figures/slots.json"
    "docs/how-it-works/course/figures/delivery.json"
    "zensical.toml"
  ]
  ++ map (page: "docs/${page}") indexPages;

  # The pages that provide the titles for links from the command help. The generated command pages
  # are left out, because they would otherwise be an input of their own generation.
  helpLinkPages = lib.fileset.toSource {
    root = ../../docs;
    fileset = lib.fileset.difference ../../docs ../../docs/reference/cli;
  };

  inherit (pkgs.chalkos) docgen;

  # Makes declarations link to the repository instead of the flake's source in the store.
  root = toString ../../.;
  repository = "https://github.com/chalkos-dev/chalkos/blob/main";
  linkDeclarations =
    opt:
    opt
    // {
      declarations = map (
        d:
        let
          relative = lib.removePrefix "${root}/" (toString d);
          # A module imported as a directory is declared in its default.nix.
          path = if lib.pathIsDirectory d then "${relative}/default.nix" else relative;
        in
        {
          name = path;
          url = "${repository}/${path}";
        }
      ) opt.declarations;
    };
  declaredIn = dir: opt: lib.all (d: lib.hasPrefix "${root}/${dir}/" (toString d)) opt.declarations;

  # The arguments of chalkos.lib.mkImages, from the modules that check them. The file has the
  # modules as attributes, so set the file as the place where the options are declared.
  arguments = lib.evalModules {
    modules = [
      {
        _file = ../../lib/images-arguments.nix;
        imports =
          let
            modules = import ../../lib/images-arguments.nix;
          in
          [
            modules.shared
            modules.images
          ];
      }
    ];
    specialArgs.defaultNixpkgs = self.inputs.nixpkgs;
  };
  argumentOptions =
    (pkgs.nixosOptionsDoc {
      options = removeAttrs arguments.options [ "_module" ];
      transformOptions = linkDeclarations;
    }).optionsJSON;

  # The documentation is generated from and checked against the images in nix/testing/fixtures.nix.
  # The reference lists the options, kinds and built-ins of the one without a flavor. The other has
  # the examples' extensions, whose documents appear on the pages. An image's own options are those
  # that the node modules declare.
  imageSystem = fixtures.plain-metal.nixos;
  # The schemas of chalkctl's cluster files and chalklab's lab file, which are built into the two
  # programs.
  fleetSchemas = ../../pkg/fleet/schemas;
  fleetKinds = [
    "fleet.chalkos.dev_v1alpha1_Cluster.json"
    "fleet.chalkos.dev_v1alpha1_MachinePool.json"
    "fleet.chalkos.dev_v1alpha1_Machine.json"
    "fleet.chalkos.dev_v1alpha1_MachineConfig.json"
  ];
  labSchema = ../../pkg/chalklab/chalklab.chalkos.dev_v1alpha1_Lab.json;
  # The schemas for checking the config documents on the pages: the kinds of the image with the Rack
  # and Hardware extensions, cluster files and the lab file.
  snippetSchemas = pkgs.runCommand "chalkos-docs-schemas" { } ''
    mkdir $out
    ln -s ${fixtures.examples-metal.nixos.config.system.build.chalkosSchemas}/*.json $out/
    ${lib.concatMapStrings (f: "ln -s ${fleetSchemas}/${f} $out/${f}\n") fleetKinds}
    ln -s ${labSchema} $out/chalklab.chalkos.dev_v1alpha1_Lab.json
  '';
  # The schemas for the config kinds page.
  kindSchemas = imageSystem.config.system.build.chalkosSchemas;
  # The schemas, facts, validators, outputs, effects and diagnostics for the built-ins page.
  builtinsImage =
    name: system:
    pkgs.linkFarm "chalkos-docs-builtins-${name}" {
      schemas = system.config.system.build.chalkosSchemas;
      "facts.json" = system.config.system.build.chalkosFacts;
      "validators.json" = system.config.system.build.chalkosValidators;
      "outputs.json" = system.config.system.build.chalkosOutputs;
      "effects.json" = system.config.system.build.chalkosEffects;
      "diagnostics.json" = system.config.system.build.chalkosDiagnostics;
    };
  imageOptions =
    (pkgs.nixosOptionsDoc {
      # chalkos's own options, and the grant that the node modules add to systemd's units.
      options = {
        inherit (imageSystem.options) chalkos;
        systemd.services = imageSystem.options.systemd.services;
      };
      transformOptions =
        opt:
        linkDeclarations opt
        // {
          visible = opt.visible && declaredIn "modules/node" opt;
        };
    }).optionsJSON;

  # The start of each options page and the end of the extension API page. docgen writes the options
  # in between.
  optionsTemplates = ./templates;

in
rec {
  inherit docgen;

  # The site, built strictly with the theme that the flavors' sites share.
  site = self.lib.docs.mkSite {
    inherit pkgs src;
    name = "chalkos-docs";
  };

  # The generated pages of docs/reference, laid out as in the repository, and zensical.toml with
  # their navigation. The pages cover the commands of chalkctl, chalklab, chalkbuild and chalkcfg,
  # the config kinds, the arguments of mkImages, the image options, the extension API, the built-ins
  # and the node API. The glossary's terms become abbreviations, which are appended to every page.
  # The states of the course's slot simulator come from the packages a node runs. Those of its
  # delivery simulator come from the checks a node runs, with the contract, the renderers and the
  # node file of the examples' extensions.
  reference =
    pkgs.runCommand "chalkos-docs-reference"
      {
        nativeBuildInputs = [
          docgen
          pkgs.buf
          pkgs.protoc-gen-go
          pkgs.chalkos.protoc-gen-connect-go
          pkgs.protoc-gen-doc
        ];
        api = lib.fileset.toSource {
          root = ../../.;
          fileset = lib.fileset.unions [
            ../../buf.yaml
            ../../buf.gen.yaml
            ../../api
          ];
        };
      }
      ''
        export HOME=$TMPDIR
        mkdir -p $out/docs/reference $out/docs/includes
        install -m 644 ${../../zensical.toml} $out/zensical.toml
        docgen cli $out/docs/reference/cli $out/zensical.toml ${helpLinkPages}
        docgen cards $out/docs ${helpLinkPages} ${lib.escapeShellArgs indexPages}
        docgen kinds $out/docs/reference/kinds.md ${kindSchemas} ${
          lib.concatMapStringsSep " " (f: "${snippetSchemas}/${f}") fleetKinds
        } ${snippetSchemas}/chalklab.chalkos.dev_v1alpha1_Lab.json
        docgen options $out/docs/reference ${optionsTemplates} ${argumentOptions}/share/doc/nixos/options.json ${imageOptions}/share/doc/nixos/options.json
        docgen builtins $out/docs/reference/builtins.md ${builtinsImage "plain" imageSystem}
        cp -r $api proto
        chmod -R u+w proto
        (cd proto && buf generate)
        cp proto/docs/reference/api.md $out/docs/reference/api.md
        docgen abbr ${../../docs/reference/glossary.md} $out/docs/includes/abbreviations.md
        docgen slots $out/docs/how-it-works/course/figures/slots.json
        docgen pipeline $out/docs/how-it-works/course/figures/delivery.json ${builtinsImage "examples" fixtures.examples-metal.nixos} ${../../examples/extensions/nodes/server1.yaml}
      '';

  # Checks that:
  #
  # - the site builds strictly,
  # - the chalkctl, chalklab, chalkbuild and chalkcfg commands on its pages exist,
  # - the config documents on the pages are valid against the schemas of an image, the cluster files
  #   and the lab file,
  # - the Nix files on the pages parse,
  # - the page of packages and programs has a row for each directory of Go code,
  # - the pages of the course name only parts and labels that their figures have.
  check =
    pkgs.runCommand "chalkos-docs-check"
      {
        nativeBuildInputs = [
          docgen
          pkgs.nixfmt
        ];
      }
      ''
        cd ${src}
        docgen check docs
        docgen yaml docs ${snippetSchemas}
        docgen nix docs $TMPDIR/nix
        docgen packages docs/contribute/packages.md ${goSources}
        docgen figures docs .
        status=0
        # A fragment must parse as an expression or, inside braces, as the attributes of a module.
        for f in $TMPDIR/nix/*.nix; do
          [ -e "$f" ] || continue
          case "$f" in
            *.fragment.nix)
              nixfmt - < "$f" > /dev/null 2>&1 || { echo '{'; cat "$f"; echo '}'; } | nixfmt - > /dev/null
              ;;
            *) nixfmt - < "$f" > /dev/null ;;
          esac || {
            echo "error: $(basename "$f"), a Nix block of the documentation named by its page and first line, does not parse" >&2
            status=1
          }
        done
        [ "$status" = 0 ]
        test -d ${site}
        touch $out
      '';

  # Fails when the generated pages in the repository differ from what the code generates.
  generated = pkgs.runCommand "chalkos-docs-generated" { } ''
    status=0
    for path in ${lib.escapeShellArgs generatedPaths}; do
      diff -ru ${src}/$path ${reference}/$path || status=1
    done
    if [ $status != 0 ]; then
      echo "error: the generated documentation is out of date; run nix run .#docgen and commit what it changes" >&2
      exit 1
    fi
    touch $out
  '';

  # Writes the generated pages into the working tree.
  write = pkgs.writeShellApplication {
    name = "chalkos-docgen";
    text = ''
      if [ ! -f zensical.toml ] || [ ! -d docs ]; then
        echo "chalkos-docgen: run it in the repository's root, where zensical.toml is" >&2
        exit 1
      fi
      # Remove the command pages first, so that a deleted command leaves no page behind.
      rm -rf docs/reference/cli
      for path in ${lib.escapeShellArgs generatedPaths}; do
        mkdir -p "$(dirname "$path")"
        cp -r --no-preserve=mode "${reference}/$path" "$(dirname "$path")/"
      done
    '';
  };

  # Serves the docs of the working tree while they are edited. Zensical cannot exclude a directory,
  # so this serves a copy without docs/superpowers and updates it every second. The theme is at
  # chalkos-theme, as in mkSite.
  serve = pkgs.writeShellApplication {
    name = "chalkos-docs-serve";
    runtimeInputs = [
      pkgs.zensical
      pkgs.rsync
    ];
    text = ''
      if [ ! -f zensical.toml ] || [ ! -d docs ]; then
        echo "chalkos-docs-serve: run it in the repository's root, where zensical.toml is" >&2
        exit 1
      fi
      work=$(mktemp -d)
      syncer=
      # Stop the copying loop before its copy is removed.
      trap 'if [ -n "$syncer" ]; then kill "$syncer" 2>/dev/null || true; wait "$syncer" 2>/dev/null || true; fi; rm -rf "$work"' EXIT
      copy() {
        rsync -a --delete --exclude /superpowers/ docs/ "$work/docs/"
        rsync -a zensical.toml "$work/zensical.toml"
        rsync -a SECURITY.md "$work/SECURITY.md"
        rsync -a --delete nix/docs/theme/ "$work/chalkos-theme/"
        ${lib.concatStrings (
          lib.mapAttrsToList (dir: paths: ''
            mkdir -p "$work/${dir}"
            rsync -a --delete ${lib.escapeShellArgs (map (path: "${dir}/${path}") paths)} "$work/${dir}/"
          '') snippets
        )}
      }
      copy
      while sleep 1; do copy; done &
      syncer=$!
      zensical serve -f "$work/zensical.toml" "$@"
    '';
  };
}
