# Evaluation tests of chalkos.lib's image functions and of the images they build. The file returns
# them in the form that lib.runTests takes. The eval check runs them.
{
  lib,
  pkgs,
  flakeLib,
}:
let
  inherit (flakeLib)
    mkImage
    mkImages
    mkInstaller
    nixosOf
    ociOf
    selectImages
    testsOf
    ;
  # acme evaluates a metal image with the given modules. acmeFlavor sets the outside flavor acmedb
  # with its hooks, and acmeDescriptor adds an orchestration descriptor that uses them.
  acme =
    modules:
    (mkImage {
      name = "acme-metal";
      platform = "metal";
      inherit modules;
    }).nixos.config;
  acmeFlavor = {
    chalkos.flavor = "acmedb";
    chalkos.hooks = {
      quorum = flakeLib.hook { program = "/bin/acmedb-hooks"; };
      facts = flakeLib.hook {
        program = "/bin/acmedb-hooks";
        role = "reader";
      };
    };
  };
  acmeDescriptor =
    { config, ... }:
    let
      inherit (flakeLib) cel on;
      hooks = config.chalkos.hooks;
    in
    {
      chalkos.orchestration = {
        inherit (hooks) facts;
        roles.voter = cel "node.status.acmedb.member";
        order = [
          {
            select = cel "role.voter";
            maxParallel = 1;
          }
        ];
        health = {
          node = [ hooks.quorum ];
          settle = "2m";
        };
        phases.beforeReboot = {
          gates = [
            (hooks.quorum.on (on.anyOf (cel "role.voter && node.name != target.name")) {
              args = {
                excluding = cel "target.name";
                reboot = true;
                name = "x";
              };
            })
          ];
          timeout = "10m";
          onTimeout = "pause";
        };
      };
    };
  inherit (import ./lib.nix { inherit lib flakeLib; })
    fails
    refuses
    etcJSON
    hasPackage
    worker
    installer
    ;
  # The images that most tests read, so that each is evaluated only once: the worker without modules
  # on metal and kvm, and the installer.
  workerImages = mkImages {
    images =
      map
        (platform: {
          name = "worker-${platform}";
          inherit platform;
        })
        [
          "metal"
          "kvm"
        ];
  };
  w = workerImages.worker-metal.nixos.config;
  # A metal image with a third party's flavor, acmedb, and the given NixOS modules.
  acmedb =
    modules:
    (mkImage {
      name = "db-metal";
      platform = "metal";
      modules = [ { chalkos.flavor = "acmedb"; } ] ++ modules;
    }).nixos.config;
in
{
  # Every image has its checker, chalkd, on its system path. A node that runs another image finds it
  # there as sw/bin/chalkd.
  testImageCarriesItsChecker = {
    expr = map (c: hasPackage "chalkd" c.environment.systemPackages) [
      w
      (acmedb [ ])
    ];
    expected = [
      true
      true
    ];
  };
  # mkImages returns the images of its list, keyed by name, and the installer. Each image is the
  # image directory with its name, platform, flavor, OCI layout, SBOM, NixOS system and tests. A KVM
  # image also has a containerDisk.
  testMkImagesNames = {
    expr =
      let
        r = mkImages {
          images = [
            {
              name = "a";
              platform = "metal";
            }
            {
              name = "b";
              platform = "kvm";
              modules = [ { chalkos.flavor = "acmedb"; } ];
            }
          ];
        };
      in
      {
        names = lib.attrNames r;
        a = {
          inherit (r.a) name platform flavor;
        };
        b = r.b.flavor;
        build = lib.all lib.isDerivation [
          r.a
          r.b
          r.installer
        ];
        installer = lib.hasInfix "chalkos-installer" r.installer.name && !(r.installer ? platform);
        oci = lib.isDerivation r.a.oci && lib.hasSuffix "-oci" r.a.oci.name;
        nixos = r.b.nixos.config.chalkos.image.name;
        tests = r.a.tests.drvPath == r.a.nixos.config.system.build.chalkosTests.drvPath;
        sbom = lib.isDerivation r.a.sbom && lib.hasSuffix "-a.spdx.json.drv" r.a.sbom.drvPath;
        containerDisk = {
          a = r.a ? containerDisk;
          b = lib.isDerivation r.b.containerDisk && lib.hasSuffix "-b-container-disk" r.b.containerDisk.name;
        };
      };
    expected = {
      names = [
        "a"
        "b"
        "installer"
      ];
      a = {
        name = "a";
        platform = "metal";
        flavor = null;
      };
      b = "acmedb";
      build = true;
      installer = true;
      oci = true;
      nixos = "b";
      tests = true;
      sbom = true;
      containerDisk = {
        a = false;
        b = true;
      };
    };
  };
  # mkImages refuses two images with the same name and an image named installer.
  testMkImagesRefusesDuplicateNames = {
    expr = {
      twice = fails (mkImages {
        images = [
          {
            name = "a";
            platform = "metal";
          }
          {
            name = "a";
            platform = "kvm";
          }
        ];
      });
      installer = fails (mkImages {
        images = [
          {
            name = "installer";
            platform = "metal";
          }
        ];
      });
    };
    expected = {
      twice = true;
      installer = true;
    };
  };
  # An image needs a name and a platform, each of lower-case letters, digits and dashes.
  testMkImageRefusesBadNames = {
    expr = {
      name =
        fails
          (mkImage {
            name = "A_b";
            platform = "metal";
          }).drvPath;
      platform =
        fails
          (mkImage {
            name = "a";
            platform = "x.y";
          }).drvPath;
      noName = fails (mkImage { platform = "metal"; }).drvPath;
      noPlatform = fails (mkImage { name = "a"; }).drvPath;
      entry = fails (mkImages {
        images = [
          {
            name = "Bad";
            platform = "metal";
          }
        ];
      });
    };
    expected = {
      name = true;
      platform = true;
      noName = true;
      noPlatform = true;
      entry = true;
    };
  };
  # selectImages returns the images that match every given field, without the installer. It refuses
  # a field that images do not have. ociOf, nixosOf and testsOf also skip the installer.
  testSelectImages = {
    expr =
      let
        r = mkImages {
          images = [
            {
              name = "a";
              platform = "metal";
            }
            {
              name = "b";
              platform = "kvm";
              modules = [ { chalkos.flavor = "acmedb"; } ];
            }
          ];
        };
      in
      {
        metal = lib.attrNames (selectImages { platform = "metal"; } r);
        acmedb = lib.attrNames (selectImages { flavor = "acmedb"; } r);
        both = lib.attrNames (
          selectImages {
            platform = "metal";
            flavor = "acmedb";
          } r
        );
        unknown = fails (selectImages { plattform = "metal"; } r);
        oci = lib.attrNames (ociOf r);
        nixos = lib.attrNames (nixosOf r);
        tests = lib.attrNames (testsOf r);
      };
    expected = {
      metal = [ "a" ];
      acmedb = [ "b" ];
      both = [ ];
      unknown = true;
      oci = [
        "a"
        "b"
      ];
      nixos = [
        "a"
        "b"
      ];
      tests = [
        "a"
        "b"
      ];
    };
  };
  testImageNameRecorded = {
    expr =
      (mkImage {
        name = "node-metal";
        platform = "metal";
      }).nixos.config.chalkos.image.name;
    expected = "node-metal";
  };
  # Each image records its name, its platform, the flavor set by its modules and the bootstrap CA.
  # The installer only has the bootstrap CA.
  testMkImagesDescribesEachImage = {
    expr =
      let
        i = mkImages {
          bootstrapCA = builtins.toFile "bootstrap-ca.pem" "PEM";
          images = [
            {
              name = "db-metal";
              platform = "metal";
              modules = [ { chalkos.flavor = "acmedb"; } ];
            }
            {
              name = "storage-metal";
              platform = "metal";
            }
          ];
        };
        summary = n: {
          name = n.config.chalkos.image.name;
          platform = n.config.chalkos.platform.name;
          inherit (n.config.chalkos) flavor;
          bootstrapCA = n.config.environment.etc ? "chalkos/bootstrap-ca.pem";
        };
      in
      lib.mapAttrs (_: i: summary i.nixos) i;
    expected = {
      installer = {
        name = null;
        platform = null;
        flavor = null;
        bootstrapCA = true;
      };
      db-metal = {
        name = "db-metal";
        platform = "metal";
        flavor = "acmedb";
        bootstrapCA = true;
      };
      storage-metal = {
        name = "storage-metal";
        platform = "metal";
        flavor = null;
        bootstrapCA = true;
      };
    };
  };
  # An image with a flavor has the flavor's name in /etc/chalkos/flavor, which chalkd reads. A plain
  # image and the installer do not have the file.
  testFlavorFile = {
    expr =
      let
        file = c: c.environment.etc."chalkos/flavor".text or null;
      in
      {
        db = file (acmedb [ ]);
        plain = file w;
        installer = file (installer [ ]);
        option = (acmedb [ ]).chalkos.flavor;
      };
    expected = {
      db = "acmedb\n";
      plain = null;
      installer = null;
      option = "acmedb";
    };
  };
  # An image has at most one flavor. Two modules that set different flavors fail when the option is
  # merged. Two modules may set the same flavor, and a null next to a flavor is ignored. fails only
  # shows that the evaluation throws, not that the merge's message is the cause.
  testFlavorsExcludeEachOther = {
    expr = {
      both = fails (acmedb [ { chalkos.flavor = "otherdb"; } ]).chalkos.flavor;
      twice = (acmedb [ { chalkos.flavor = "acmedb"; } ]).chalkos.flavor;
      withNull = (acmedb [ { chalkos.flavor = null; } ]).chalkos.flavor;
    };
    expected = {
      both = true;
      twice = "acmedb";
      withNull = "acmedb";
    };
  };
  # The module of an outside flavor sets chalkos.flavor in the same way as chalkos's own modules.
  testOutsideFlavor = {
    expr =
      (mkImage {
        name = "acme-metal";
        platform = "metal";
        modules = [ { chalkos.flavor = "acmedb"; } ];
      }).nixos.config.environment.etc."chalkos/flavor".text;
    expected = "acmedb\n";
  };
  # Hooks and a descriptor need a flavor.
  testHooksNeedAFlavor = {
    expr =
      fails
        (acme [ { chalkos.hooks.x = flakeLib.hook { program = "/bin/x"; }; } ]).environment.etc;
    expected = true;
  };
  testOrchestrationNeedsAFlavor = {
    expr = fails (acme [ { chalkos.orchestration.roles.a = flakeLib.cel "true"; } ]).environment.etc;
    expected = true;
  };
  # A hook without a program fails, because chalkd has no built-in hooks to run instead.
  testHookNeedsAProgram = {
    expr =
      fails
        (acme [
          acmeFlavor
          { chalkos.hooks.x.role = "reader"; }
        ]).environment.etc;
    expected = true;
  };
  # A program hook may have the role node. chalkd tells it which node calls.
  testHooksTakeTheNodeRole = {
    expr =
      fails
        (acme [
          acmeFlavor
          {
            chalkos.hooks.x = flakeLib.hook {
              program = "/bin/x";
              role = "node";
            };
          }
        ]).environment.etc."chalkos/hooks.json".source;
    expected = false;
  };
  # The file from which chalkd reads the certificates and trusts of services that Status reports.
  testStatusFiles = {
    expr =
      builtins.fromJSON
        (acme [
          {
            chalkos.certificates.server.file = "/var/lib/acme/server.crt";
            chalkos.trusts.ca.files = [ "/var/lib/acme/ca.crt" ];
          }
        ]).environment.etc."chalkos/status-files.json".text;
    expected = {
      certificates.server = {
        file = "/var/lib/acme/server.crt";
        optional = false;
      };
      trusts.ca.files = [ "/var/lib/acme/ca.crt" ];
    };
  };
  # renewVia sets the Endpoint through which a node renews its certificate, in the form chalkd
  # reads.
  testRenewVia = {
    expr =
      builtins.fromJSON
        (acme [
          {
            chalkos.nodeCertificate.renewVia.endpoint = flakeLib.cel "'issuers'";
          }
        ]).environment.etc."chalkos/node-certificate.json".text;
    expected = {
      renewVia = {
        endpoint = "'issuers'";
        port = "chalkd";
      };
    };
  };
  # The delivery check must be one of the hooks in chalkos.hooks.
  testDeliveryCheckIsAHook = {
    expr =
      fails
        (acme [
          acmeFlavor
          {
            chalkos.hooks.x = flakeLib.hook { program = "/bin/x"; };
            chalkos.nodeHooks.deliveryCheck = {
              name = "y";
              builtin = false;
              program = "/bin/y";
            };
          }
        ]).environment.etc."chalkos/hooks.json".source;
    expected = true;
  };
  # A step calls a hook through its attribute of chalkos.hooks, so a misspelt name is a missing
  # attribute. builtins.tryEval cannot catch that error, so the test only shows that the attribute
  # is missing.
  testMisspeltHookFails = {
    expr =
      let
        hooks = (acme [ acmeFlavor ]).chalkos.hooks;
      in
      {
        misspelt = hooks ? qorum;
        spelt = hooks ? quorum;
      };
    expected = {
      misspelt = false;
      spelt = true;
    };
  };
  # The descriptor's JSON. CEL becomes its expression and a Nix value its CEL literal. A hook in
  # place of a step becomes a step. Unset options are left out.
  testDescriptorJSON = {
    expr =
      builtins.fromJSON
        (acme [
          acmeFlavor
          acmeDescriptor
        ]).system.build.chalkosOrchestrationSource;
    expected = {
      apiVersion = "orchestration.chalkos.dev/v1alpha1";
      flavor = "acmedb";
      facts.hook = "facts";
      roles.voter = "node.status.acmedb.member";
      order = [
        {
          select = "role.voter";
          maxParallel = 1;
        }
      ];
      health = {
        node = [ { hook = "quorum"; } ];
        settle = "2m";
      };
      phases.beforeReboot = {
        gates = [
          {
            hook = "quorum";
            on.anyOf = "role.voter && node.name != target.name";
            args = {
              excluding = "target.name";
              reboot = "true";
              name = ''"x"'';
            };
          }
        ];
        timeout = "10m";
        onTimeout = "pause";
      };
    };
  };
  # A simulation test needs the image's descriptor. The tests' JSON, which chalkos-rules runs, only
  # has the config tests, here those of every image.
  testSimulationNeedsADescriptor =
    let
      test.chalkos.tests.upgrade = flakeLib.simulation { scenarios = ./fixtures; };
      jsonOf = c: c.system.build.chalkosTestsJSON.text;
    in
    {
      expr = {
        withoutDescriptor = fails (
          jsonOf (acme [
            acmeFlavor
            test
          ])
        );
        withDescriptor = fails (
          jsonOf (acme [
            acmeFlavor
            acmeDescriptor
            test
          ])
        );
        tests =
          lib.attrNames
            (builtins.fromJSON (
              builtins.unsafeDiscardStringContext (
                jsonOf (acme [
                  acmeFlavor
                  acmeDescriptor
                  test
                ])
              )
            )).tests;
      };
      expected = {
        withoutDescriptor = true;
        withDescriptor = false;
        tests = [
          "chrony-empty"
          "chrony-servers"
          "networkd-none"
          "networkd-static"
          "networkd-vlan"
        ];
      };
    };
  # A test has either a config or a simulation, not both and not neither.
  testTestTakesConfigOrSimulation =
    let
      config = ../../modules/node/examples/networkd/none.yaml;
      refused =
        test:
        fails
          (acme [
            acmeFlavor
            acmeDescriptor
            { chalkos.tests.t = test; }
          ]).system.build.chalkosTestsJSON.text;
      inherit (flakeLib.simulation { scenarios = ./fixtures; }) simulation;
    in
    {
      expr = {
        neither = refused { };
        both = refused { inherit config simulation; };
        config = refused { inherit config; };
        simulation = refused { inherit simulation; };
      };
      expected = {
        neither = true;
        both = true;
        config = false;
        simulation = false;
      };
    };
  # A node health hook is either only a hook, or a step whose arguments can refer to the booting
  # node. Node health hooks take no on. A step with on still evaluates, and the check derivation
  # refuses it later.
  testNodeHealthSteps = {
    expr =
      (builtins.fromJSON
        (acme [
          acmeFlavor
          (
            { config, ... }:
            let
              inherit (flakeLib) cel on;
              inherit (config.chalkos) hooks;
            in
            {
              chalkos.orchestration.health.node = [
                hooks.facts
                {
                  hook = "quorum";
                  args.excluding = cel "node.name";
                }
                (hooks.quorum.on (on.anyOf (cel "role.voter")) { })
              ];
            }
          )
        ]).system.build.chalkosOrchestrationSource
      ).health.node;
    expected = [
      { hook = "facts"; }
      {
        hook = "quorum";
        args.excluding = "node.name";
      }
      {
        hook = "quorum";
        on.anyOf = "role.voter";
      }
    ];
  };
  # A rotation's JSON. each and finishAfter are CEL, and the steps have the same form as a phase's.
  # A hook in place of a step becomes a step. Unset options are left out.
  testRotationJSON = {
    expr =
      (builtins.fromJSON
        (acme [
          acmeFlavor
          (
            { config, ... }:
            let
              inherit (flakeLib) cel on;
              inherit (config.chalkos) hooks;
            in
            {
              chalkos.orchestration.rotations = {
                cas = {
                  each = cel "role.voter";
                  before = hooks.facts;
                  gate = hooks.facts.on on.target { };
                  hooks = [ (hooks.quorum.on on.target { args.excluding = cel "rotation.phase"; }) ];
                  refresh = hooks.quorum.on (on.anyOf (cel "role.voter")) { };
                  finishAfter = cel "duration('1h')";
                  finishGuards.drained =
                    hooks.facts.on (on.anyOf (cel "true")) { args.since = cel "string(rotation.switched)"; }
                    // {
                      expectWithin = "30m";
                      refreshOnRetry = true;
                      overridable = false;
                    };
                  finishGuards.current = hooks.facts.on (on.each (cel "true")) { };
                };
                tokenKey = { };
              };
            }
          )
        ]).system.build.chalkosOrchestrationSource
      ).rotations;
    expected = {
      cas = {
        each = "role.voter";
        before.hook = "facts";
        gate = {
          hook = "facts";
          on = "target";
        };
        hooks = [
          {
            hook = "quorum";
            on = "target";
            args.excluding = "rotation.phase";
          }
        ];
        refresh = {
          hook = "quorum";
          on.anyOf = "role.voter";
        };
        finishAfter = "duration('1h')";
        finishGuards = {
          drained = {
            hook = "facts";
            on.anyOf = "true";
            args.since = "string(rotation.switched)";
            expectWithin = "30m";
            refreshOnRetry = true;
            overridable = false;
          };
          current = {
            hook = "facts";
            on.each = "true";
          };
        };
      };
      tokenKey = { };
    };
  };
  # The former options for pausing a rotation, pauseAfter, notes and finishGate, fail the
  # evaluation.
  testRotationPausesAreGone = {
    expr =
      map
        (
          option:
          (builtins.tryEval (
            builtins.deepSeq
              (acme [
                acmeFlavor
                { chalkos.orchestration.rotations.cas.${option} = [ "refresh" ]; }
              ]).system.build.chalkosOrchestrationSource
              null
          )).success
        )
        [
          "pauseAfter"
          "notes"
          "finishGate"
        ];
    expected = [
      false
      false
      false
    ];
  };
  # bootstrap and join as JSON. CEL becomes its expression, and join's waves have the same form as
  # order's. Unset options are left out.
  testBootstrapJoinJSON = {
    expr =
      let
        d =
          builtins.fromJSON
            (acme [
              acmeFlavor
              (
                { config, ... }:
                let
                  inherit (flakeLib) cel on;
                  inherit (config.chalkos) hooks;
                in
                {
                  chalkos.orchestration = {
                    bootstrap = {
                      select = cel "role.voter";
                      actions = [ (hooks.quorum.on on.target { }) ];
                      done = [ "BOOTSTRAPPED" ];
                      clusterId = cel "steps.quorum.facts.id";
                    };
                    join = {
                      order = [
                        {
                          select = cel "role.voter";
                          maxParallel = 1;
                        }
                      ];
                      joined = cel "node.status.acmedb.member";
                      timeout = "30m";
                    };
                  };
                }
              )
            ]).system.build.chalkosOrchestrationSource;
      in
      {
        inherit (d) bootstrap join;
      };
    expected = {
      bootstrap = {
        select = "role.voter";
        actions = [
          {
            hook = "quorum";
            on = "target";
          }
        ];
        done = [ "BOOTSTRAPPED" ];
        clusterId = "steps.quorum.facts.id";
      };
      join = {
        order = [
          {
            select = "role.voter";
            maxParallel = 1;
          }
        ];
        joined = "node.status.acmedb.member";
        timeout = "30m";
      };
    };
  };
  # A disruptive gate must give a reason.
  testDisruptiveShape = {
    expr =
      fails
        (acme [
          acmeFlavor
          (
            { config, ... }:
            {
              chalkos.orchestration.phases.beforeReboot.gates = [
                (config.chalkos.hooks.quorum.on flakeLib.on.target {
                  disruptive.when = flakeLib.cel "true";
                })
              ];
            }
          )
        ]).system.build.chalkosOrchestrationSource;
    expected = true;
  };
  # A duration must have the form that Go reads.
  testExpectDegradedShape = {
    expr =
      fails
        (acme [
          acmeFlavor
          {
            chalkos.orchestration.phases.beforeReboot.expectDegraded = {
              when = flakeLib.cel "true";
              for = "15 minutes";
            };
          }
        ]).system.build.chalkosOrchestrationSource;
    expected = true;
  };
  # derivesFrom defaults to the materials from which the operation's issue steps issue. A given list
  # replaces the default.
  testOperationDerivesFrom = {
    expr = map (o: o.derivesFrom) [
      (flakeLib.operation {
        help = "h";
        steps = [
          (flakeLib.on.engine.issue {
            name = "a";
            from = "ca";
            subject.commonName = flakeLib.cel "'a'";
            validity = flakeLib.cel "'1h'";
          })
          (flakeLib.on.engine.issue {
            name = "b";
            from = "ca";
            subject.commonName = flakeLib.cel "'b'";
            validity = flakeLib.cel "'1h'";
          })
        ];
      })
      (flakeLib.operation {
        help = "h";
        derivesFrom = [ "proxyCA" ];
        steps = [ ];
      })
    ];
    expected = [
      [ "ca" ]
      [ "proxyCA" ]
    ];
  };

  # The JSON of operations. The arguments become a JSON Schema of the flags that chalkctl offers.
  # In the steps, CEL becomes its expression, a Nix value its CEL literal and a render step has the
  # text of its template.
  testOperationJSON = {
    expr =
      (builtins.fromJSON
        (acme [
          acmeFlavor
          acmeDescriptor
          (
            { config, ... }:
            let
              inherit (flakeLib) cel on operation;
            in
            {
              chalkos.orchestration.commands.names = [
                "acmedb"
                "adb"
              ];
              chalkos.orchestration.operations = {
                credential = operation {
                  help = "Write a credential";
                  args = {
                    user = lib.mkOption {
                      type = lib.types.str;
                      default = "admin";
                    };
                    groups = lib.mkOption {
                      type = lib.types.listOf lib.types.str;
                      default = [ "ops" ];
                    };
                    validity = lib.mkOption {
                      type = flakeLib.types.duration;
                      default = "8h";
                      description = "How long the credential is valid.";
                    };
                  };
                  steps = [
                    (on.engine.issue {
                      name = "credential";
                      from = "ca";
                      subject = {
                        commonName = cel "args.user";
                        organizations = cel "args.groups";
                      };
                      validity = cel "args.validity";
                    })
                    (on.engine.render {
                      template = ./fixtures/operation/kubeconfig.tmpl;
                      values = {
                        endpoint = cel.endpointURL "config.documents.Cluster.spec.endpoint";
                        credential = cel "steps.credential";
                        cluster = "lab";
                      };
                      output = {
                        name = "kubeconfig";
                        type = "credential";
                        file = {
                          default = "kubeconfig";
                          mode = "0600";
                        };
                      };
                    })
                  ];
                };
                members = operation {
                  help = "List the members";
                  steps = [
                    (config.chalkos.hooks.quorum.on (on.anyOf (cel "role.voter")) {
                      args.excluding = "";
                      output = {
                        name = "members";
                        type = "table";
                      };
                    })
                  ];
                };
              };
            }
          )
        ]).system.build.chalkosOrchestrationSource
      ).operations
      // {
        inherit
          (builtins.fromJSON
            (acme [
              acmeFlavor
              { chalkos.orchestration.commands.names = [ "acmedb" ]; }
            ]).system.build.chalkosOrchestrationSource
          )
          commands
          ;
      };
    expected = {
      commands.names = [ "acmedb" ];
      credential = {
        help = "Write a credential";
        derivesFrom = [ "ca" ];
        args = {
          type = "object";
          properties = {
            user = {
              type = "string";
              default = "admin";
            };
            groups = {
              type = "array";
              items.type = "string";
              default = [ "ops" ];
            };
            validity = {
              type = "string";
              format = "duration";
              default = "8h";
              description = "How long the credential is valid.";
            };
          };
        };
        steps = [
          {
            name = "credential";
            engine = "issue";
            issue = {
              from = "ca";
              usages = [ "client" ];
              subject = {
                commonName = "args.user";
                organizations = "args.groups";
              };
              validity = "args.validity";
            };
          }
          {
            name = "render";
            engine = "render";
            render = {
              template = "server: {{.endpoint}}\ncertificate: {{.credential.cert}}\n";
              values = {
                endpoint = "endpoints[(config.documents.Cluster.spec.endpoint).endpointRef.name].urls[(config.documents.Cluster.spec.endpoint).endpointRef.port]";
                credential = "steps.credential";
                cluster = ''"lab"'';
              };
            };
            output = {
              name = "kubeconfig";
              type = "credential";
              file = {
                default = "kubeconfig";
                mode = "0600";
              };
            };
          }
        ];
      };
      members = {
        help = "List the members";
        steps = [
          {
            hook = "quorum";
            on.anyOf = "role.voter";
            args.excluding = ''""'';
            output = {
              name = "members";
              type = "table";
            };
          }
        ];
      };
    };
  };
  # An argument whose type chalkctl cannot turn into a flag fails the evaluation.
  testOperationArgumentType = {
    expr =
      fails
        (flakeLib.operation {
          help = "x";
          args.x = lib.mkOption { type = lib.types.attrsOf lib.types.int; };
          steps = [ ];
        }).args;
    expected = true;
  };
  # effects.json has the order for live apply: links after networkd.
  testBuiltinEffectPrerequisites = {
    expr = lib.genAttrs [ "networkd" "links" ] (name: (etcJSON "effects.json" w).${name}.after or [ ]);
    expected = {
      networkd = [ ];
      links = [ "networkd" ];
    };
  };
  # A plain image only forwards packets if its modules ask for it.
  testForwarding = {
    expr =
      let
        forwarding =
          c:
          lib.filterAttrs (
            k: _:
            lib.elem k [
              "net.ipv4.ip_forward"
              "net.ipv6.conf.all.forwarding"
            ]
          ) c.boot.kernel.sysctl;
        plainForwarding =
          (mkImage {
            name = "plain-metal";
            platform = "metal";
            modules = [ { chalkos.forwarding.enable = true; } ];
          }).nixos.config;
      in
      {
        plain = forwarding w;
        asked = forwarding plainForwarding;
      };
    expected = {
      plain = { };
      asked = {
        "net.ipv4.ip_forward" = 1;
        "net.ipv6.conf.all.forwarding" = 1;
      };
    };
  };
  # An image has its platform's modules, the modules for every image and its own. The installer only
  # has its own. In a list that both define, the image's entries come before those for every image.
  testMkImagesAppliesModules = {
    expr =
      let
        mark = m: { boot.kernelParams = [ m ]; };
        i = mkImages {
          modules = [ (mark "every") ];
          images = [
            {
              name = "node-metal";
              platform = "metal";
              modules = [ (mark "image") ];
            }
          ];
          installer.modules = [ (mark "installer") ];
        };
        marks =
          n:
          lib.filter (
            p:
            lib.elem p [
              "every"
              "image"
              "installer"
            ]
          ) n.config.boot.kernelParams;
      in
      {
        node = marks i.node-metal.nixos;
        installer = marks i.installer.nixos;
        # chalkos's own metal module is also used: it sets the consoles.
        console = lib.any (
          d: lib.hasSuffix "modules/platforms/metal.nix" d.file
        ) i.node-metal.nixos.options.chalkos.consoles.definitionsWithLocations;
      };
    expected = {
      node = [
        "image"
        "every"
      ];
      installer = [ "installer" ];
      console = true;
    };
  };
  # mkImages, mkImage and the entries of mkImages's list refuse unknown arguments. A platform that
  # chalkos has no modules for is accepted. It only has the image's modules.
  testMkImagesRefuses = {
    expr = {
      unknown = fails (mkImages {
        variants.node = { };
      });
      unknownEntry = fails (mkImages {
        images = [
          {
            name = "a";
            platform = "metal";
            flavor = "acmedb";
          }
        ];
      });
      unknownImage =
        fails
          (mkImage {
            name = "a";
            platform = "metal";
            platforms = [ "kvm" ];
          }).drvPath;
      custom =
        (mkImage {
          name = "node-esxi-8";
          platform = "esxi-8";
        }).nixos.config.chalkos.platform.name;
    };
    expected = {
      unknown = true;
      unknownEntry = true;
      unknownImage = true;
      custom = "esxi-8";
    };
  };
  # The container platform's image is a container. It keeps the system's shell checks. It sets no
  # kernel-wide sysctl and refuses one set by the image's modules.
  #
  # chalkbuild oci makes its OCI layout from its image directory and its stream. The stream in the
  # image's output is for docker load.
  testContainerPlatform =
    let
      image =
        modules:
        mkImage {
          name = "worker-container";
          platform = "container";
          inherit modules;
        };
      plain = image [ ];
      c = plain.nixos.config;
      set =
        cfg: lib.filter (k: cfg.boot.kernel.sysctl.${k} != null) (lib.attrNames cfg.boot.kernel.sysctl);
    in
    {
      expr = {
        isContainer = c.boot.isContainer;
        netOnly = lib.all (lib.hasPrefix "net.") (set c);
        global =
          refuses "set vm.swappiness on the host instead"
            (image [
              { boot.kernel.sysctl."vm.swappiness" = 10; }
            ]).nixos.config;
        net =
          refuses "sysctls alone"
            (image [ { boot.kernel.sysctl."net.ipv4.ip_forward" = 1; } ]).nixos.config;
        shellsForbidden = c.system.forbiddenDependenciesRegexes != [ ];
        oci = lib.isDerivation plain.oci && lib.hasSuffix "-oci" plain.oci.name;
        ociCommand = lib.all (s: lib.hasInfix s plain.oci.buildCommand) [
          "chalkbuild oci --stream /nix/store/"
          "-worker-container-image/stream /nix/store/"
          "-worker-container-image/image $out"
        ];
        stream = lib.hasInfix "$out/stream" plain.buildCommand;
      };
      expected = {
        isContainer = true;
        netOnly = true;
        global = true;
        net = false;
        shellsForbidden = true;
        oci = true;
        ociCommand = true;
        stream = true;
      };
    };
  # osCAOf was removed, because no image contains a cluster's CA.
  testOSCAOfIsGone = {
    expr = flakeLib ? osCAOf;
    expected = false;
  };
  # mkImage no longer has the argument osCA.
  testMkImageRefusesOSCA = {
    expr =
      fails
        (mkImage {
          name = "node-metal";
          platform = "metal";
          osCA = builtins.toFile "secrets.pub.json" "{}";
        }).drvPath;
    expected = true;
  };
  # An image that declares materials needs a flavor.
  testSecretsWithoutAFlavorFail = {
    expr =
      refuses "chalkos.secrets declares materials, but the image has no flavor; set chalkos.flavor"
        (mkImage {
          name = "plain-metal";
          platform = "metal";
          modules = [ { chalkos.secrets.materials.token.type = "random"; } ];
        }).nixos.config;
    expected = true;
  };
  testUnknownMaterialTypeFails = {
    expr =
      fails
        (acmedb [ { chalkos.secrets.materials.token.type = "x509"; } ]).chalkos.secrets.materials;
    expected = true;
  };
  testNodeIssuerSharedWithoutKeyFails = {
    expr =
      refuses "chalkos.secrets.shares[0]: nodeIssuer is core material a flavor shares only with key"
        (acmedb [
          {
            chalkos.secrets.shares = [
              {
                to = flakeLib.cel "true";
                trust = [ "nodeIssuer" ];
              }
            ];
          }
        ]);
    expected = true;
  };
  testShareOfAnUndeclaredMaterialFails = {
    expr =
      refuses "chalkos.secrets.shares[0]: nope is declared neither as a material nor as a leaf"
        (acmedb [
          {
            chalkos.secrets.shares = [
              {
                to = flakeLib.cel "true";
                key = [ "nope" ];
              }
            ];
          }
        ]);
    expected = true;
  };
  testLeafFromANonCAFails = {
    expr =
      refuses "chalkos.secrets.leaves.replication: from names clusterToken, which is no x509-ca material"
        (acmedb [
          {
            chalkos.secrets = {
              materials.clusterToken.type = "random";
              leaves.replication = {
                from = "clusterToken";
                subject.commonName = flakeLib.cel "node.name";
                usages = [ "server" ];
                lifetime = "90d";
              };
            };
          }
        ]);
    expected = true;
  };
  testGrantToAnUndeclaredMaterialFails = {
    expr =
      refuses
        "chalkos.secrets.grantTo.acmedb.service: nope is declared neither as a material nor as a leaf"
        (acmedb [ { chalkos.secrets.grantTo."acmedb.service" = [ "nope" ]; } ]);
    expected = true;
  };
  # hooks.json lists the materials that a hook program gets. Each must be declared or be node.
  testHookMaterials = {
    expr = {
      undeclared =
        fails
          (acme [
            acmeFlavor
            {
              chalkos.hooks.x = flakeLib.hook {
                program = "/bin/x";
                materials = [ "nope" ];
              };
            }
          ]).environment.etc."chalkos/hooks.json".source;
      spec =
        (builtins.fromJSON (
          builtins.readFile
            (acme [
              acmeFlavor
              {
                chalkos.hooks.x = flakeLib.hook {
                  program = "/bin/x";
                  materials = [ "node" ];
                };
              }
            ]).system.build.chalkosHooksSpec
        )).x.materials;
    };
    expected = {
      undeclared = true;
      spec = [ "node" ];
    };
  };
  # A unit may be granted node, the node's own certificate. No declared material may have that name.
  testGrantToNode = {
    expr = {
      grant = refuses "chalkos.secrets.grantTo.acmedb.service: node is declared" (acmedb [
        { chalkos.secrets.grantTo."acmedb.service" = [ "node" ]; }
      ]);
      material = refuses "chalkos.secrets.materials.node: the name is core material's" (acmedb [
        { chalkos.secrets.materials.node.type = "random"; }
      ]);
    };
    expected = {
      grant = false;
      material = true;
    };
  };
  # A unit with granted materials loads them as credentials from the directory that chalkd writes
  # for it. The image's build checks that the unit runs something.
  testGrantToAddsTheCredentials = {
    expr =
      let
        c = acmedb [
          {
            chalkos.secrets.materials.clusterToken.type = "random";
            chalkos.secrets.grantTo."acmedb.service" = [ "clusterToken" ];
            systemd.services.acmedb.serviceConfig.ExecStart = "/bin/true";
          }
        ];
        check = lib.findFirst (
          d: lib.hasInfix "chalkos-material-grants-check" d.name
        ) null c.chalkos.imageDirectory.checks;
      in
      {
        inherit (c.systemd.services.acmedb.serviceConfig) LoadCredential SetCredential;
        checked = check != null && lib.hasInfix "acmedb.service" check.buildCommand;
      };
    expected = {
      LoadCredential = [ "material:/run/chalkos/materials/acmedb.service" ];
      SetCredential = [ "material:none" ];
      checked = true;
    };
  };
  # The build check fails if a granted unit runs nothing.
  testGrantToAUnitThatRunsNothingFails = {
    expr =
      let
        c = acmedb [
          {
            chalkos.secrets.materials.clusterToken.type = "random";
            chalkos.secrets.grantTo."nope.service" = [ "clusterToken" ];
          }
        ];
        check = lib.findFirst (
          d: lib.hasInfix "chalkos-material-grants-check" d.name
        ) null c.chalkos.imageDirectory.checks;
      in
      lib.hasInfix "grants materials to $unit, which runs nothing" check.buildCommand;
    expected = true;
  };
  # The third-party declarations from docs/build/pass-secrets.md appear in secrets.json as declared.
  testSecretsJSONOfAThirdParty = {
    expr = etcJSON "secrets.json" (acmedb [
      {
        chalkos.secrets = {
          materials.replicationCA = {
            type = "x509-ca";
            subject.commonName = "acmedb replication";
            lifetime = "5y";
          };
          materials.clusterToken = {
            type = "random";
            bytes = 32;
          };
          leaves.replication = {
            from = "replicationCA";
            subject.commonName = flakeLib.cel "node.name";
            dnsNames = flakeLib.cel "[node.name]";
            usages = [
              "server"
              "client"
            ];
            lifetime = "90d";
            renewBefore = "30d";
          };
          shares = [
            {
              to = flakeLib.cel "role.voter";
              trust = [ "replicationCA" ];
              key = [ "clusterToken" ];
              leaves = [ "replication" ];
            }
          ];
          grantTo."acmedb.service" = [
            "replicationCA"
            "clusterToken"
            "replication"
          ];
        };
      }
    ]);
    expected = {
      apiVersion = "secrets.chalkos.dev/v1alpha1";
      flavor = "acmedb";
      materials = {
        replicationCA = {
          type = "x509-ca";
          subject = {
            commonName = "acmedb replication";
            organizations = [ ];
          };
          algorithm = "ecdsa-p256";
          lifetime = "5y";
        };
        clusterToken = {
          type = "random";
          bytes = 32;
        };
      };
      leaves.replication = {
        from = "replicationCA";
        subject = {
          commonName = "node.name";
          organizations = [ ];
        };
        dnsNames = "[node.name]";
        usages = [
          "server"
          "client"
        ];
        lifetime = "90d";
        renewBefore = "30d";
      };
      shares = [
        {
          to = "role.voter";
          key = [ "clusterToken" ];
          trust = [ "replicationCA" ];
          leaves = [ "replication" ];
        }
      ];
      grantTo."acmedb.service" = [
        "replicationCA"
        "clusterToken"
        "replication"
      ];
    };
  };
  # secrets.json has crossSign only for an x509-ca that sets it.
  testSecretsJSONOfCrossSign = {
    expr =
      lib.mapAttrs (_: m: m.crossSign or null)
        (etcJSON "secrets.json" (acmedb [
          {
            chalkos.secrets.materials = {
              servingCA = {
                type = "x509-ca";
                subject.commonName = "acmedb serving";
                crossSign = true;
              };
              replicationCA = {
                type = "x509-ca";
                subject.commonName = "acmedb replication";
              };
            };
          }
        ])).materials;
    expected = {
      servingCA = true;
      replicationCA = null;
    };
  };
  # Only an x509-ca can have crossSign.
  testCrossSignOfARandomFails = {
    expr = refuses "chalkos.secrets.materials.token: crossSign applies to an x509-ca alone" (acmedb [
      {
        chalkos.secrets.materials.token = {
          type = "random";
          crossSign = true;
        };
      }
    ]);
    expected = true;
  };
  # cel "…" marks a CEL expression. cel also has helpers as attributes, such as cel.specs.
  testCelIsCallable = {
    expr = {
      expression = (flakeLib.cel "node.name").__cel;
      specs = lib.isString (flakeLib.cel.specs "config" "v1" "Kind");
    };
    expected = {
      expression = "node.name";
      specs = true;
    };
  };
  # mkImage evaluates the image with the given nixpkgs and module arguments. It adds chalkosLib to
  # the arguments and does not change nixpkgs's lib.
  testMkImageUsesItsNixpkgs = {
    expr =
      let
        n =
          (mkImage {
            name = "node-metal";
            platform = "metal";
            nixpkgs.lib = lib // {
              nixosSystem = args: {
                marker = "custom";
                config.system.build.chalkosImage = { };
                inherit (args) specialArgs;
                passesLib = args ? lib;
              };
            };
            specialArgs.answer = 42;
          }).nixos;
      in
      {
        inherit (n) marker passesLib;
        inherit (n.specialArgs) answer;
        chalkosLib = n.specialArgs.chalkosLib ? mkOption;
      };
    expected = {
      marker = "custom";
      passesLib = false;
      answer = 42;
      chalkosLib = true;
    };
  };
  # An image's modules get chalkosLib without the functions that build images. nixpkgs's lib has no
  # chalkos attribute.
  testImageModulesGetChalkosLib = {
    expr =
      builtins.fromJSON
        (worker [
          (
            { chalkosLib, lib, ... }:
            {
              environment.etc."chalkos-test/lib.json".text = builtins.toJSON {
                libChalkos = lib ? chalkos;
                mkOption = chalkosLib ? mkOption;
                mkImage = chalkosLib ? mkImage;
              };
            }
          )
        ]).environment.etc."chalkos-test/lib.json".text;
    expected = {
      libChalkos = false;
      mkOption = true;
      mkImage = false;
    };
  };
  # mkImage refuses a module argument named chalkosLib, because that name is chalkos's own.
  testMkImageRefusesChalkosLibArgument = {
    expr =
      fails
        (mkImage {
          name = "node-metal";
          platform = "metal";
          specialArgs.chalkosLib = flakeLib;
        }).nixos.config.chalkos.image.name;
    expected = true;
  };
  # The flake's lib has the functions that build images and the helpers of chalkosLib. The helpers
  # also work outside an image.
  testFlakeLibOutsideAnImage = {
    expr = {
      images = lib.all (n: flakeLib ? ${n}) [
        "mkImage"
        "mkImages"
        "mkInstaller"
        "selectImages"
        "ociOf"
        "nixosOf"
        "testsOf"
      ];
      rules =
        (flakeLib.mkOption {
          type = lib.types.str;
          rules = [
            {
              rule = "self == oldSelf";
              message = "immutable";
            }
          ];
        })."x-chalkos-rules";
      template = flakeLib.render.template ../../modules/testing/greeting.tmpl;
    };
    expected = {
      images = true;
      rules = [
        {
          rule = "self == oldSelf";
          message = "immutable";
        }
      ];
      template.template = ../../modules/testing/greeting.tmpl;
    };
  };
  testImageRunsChalkd = {
    expr =
      let
        services = w.systemd.services;
      in
      {
        chalkd = services.chalkd.wantedBy;
        config = services.chalkos-config.before;
        # chalkd opens no packet sockets, and its unit removes no capabilities.
        packets = lib.elem "AF_PACKET" services.chalkd.serviceConfig.RestrictAddressFamilies;
        capabilities =
          services.chalkd.serviceConfig ? CapabilityBoundingSet || services.chalkd.serviceConfig ? User;
      };
    expected = {
      packets = false;
      capabilities = false;
      chalkd = [ "multi-user.target" ];
      config = [
        "sysinit.target"
        "network-pre.target"
        "systemd-networkd.service"
      ];
    };
  };
  # Nodes and the installer only resolve names through DNS. systemd-resolved answers no LLMNR or
  # multicast DNS queries on their links.
  testNodesResolveNoLinkLocalNames = {
    expr =
      let
        i = workerImages;
        conf = config: lib.splitString "\n" config.environment.etc."systemd/resolved.conf".text;
      in
      map
        (lines: {
          llmnr = lib.elem "LLMNR=false" lines;
          mdns = lib.elem "MulticastDNS=false" lines;
        })
        [
          (conf i.worker-metal.nixos.config)
          (conf i.installer.nixos.config)
        ];
    expected = lib.replicate 2 {
      llmnr = true;
      mdns = true;
    };
  };
  # With mkImage's argument bootstrapCA, the image contains the CA as a file. There is no option
  # chalkos.bootstrapCA; modules use chalkos.maintenance.bootstrapCA.
  testImagesCarryBootstrapCA = {
    expr =
      let
        withCA = mkImage {
          name = "worker-metal";
          platform = "metal";
          bootstrapCA = builtins.toFile "bootstrap-ca.pem" "PEM";
        };
      in
      {
        withoutCA = w.environment.etc ? "chalkos/bootstrap-ca.pem";
        withCA = withCA.nixos.config.environment.etc ? "chalkos/bootstrap-ca.pem";
        setting = withCA.nixos.config.chalkos ? bootstrapCA;
      };
    expected = {
      withoutCA = false;
      withCA = true;
      setting = false;
    };
  };
  # chalkd pulls images over HTTPS: nodes for upgrades, the installer for installs. Go's crypto/x509
  # reads the system trust store at /etc/ssl/certs/ca-certificates.crt.
  testImageHasTheCABundle = {
    expr =
      let
        i = workerImages;
        has = config: config.environment.etc ? "ssl/certs/ca-certificates.crt";
      in
      {
        node = has i.worker-metal.nixos.config;
        installer = has i.installer.nixos.config;
      };
    expected = {
      node = true;
      installer = true;
    };
  };
  testChrony = {
    expr =
      let
        summary = c: {
          chrony = c.services.chrony.enable;
          timesyncd = c.services.timesyncd.enable;
          servers = c.services.chrony.servers;
          sourcedirs = lib.filter (lib.hasPrefix "sourcedir") (
            lib.splitString "\n" c.services.chrony.extraConfig
          );
          dhcpPath = c.systemd.paths ? chalkos-chrony-dhcp;
          # Read the servers that DHCP announced at boot once networkd is up, not only after a
          # change.
          dhcpAtBoot =
            c.systemd.services ? chalkos-chrony-dhcp
            && lib.elem "multi-user.target" c.systemd.services.chalkos-chrony-dhcp.wantedBy
            && lib.elem "systemd-networkd.service" c.systemd.services.chalkos-chrony-dhcp.after;
          dhcpDir = lib.elem "d /run/chalkos/chrony-dhcp 0755 root root - -" c.systemd.tmpfiles.rules;
          dhcpGrant = (etcJSON "services.json" c).chalkos-chrony-dhcp.kinds;
          dhcpReadsConfig = lib.hasSuffix "/bin/chalkd chrony-dhcp /run/chalkos/chrony-dhcp/dhcp.sources" c.systemd.services.chalkos-chrony-dhcp.serviceConfig.ExecStart;
          # The unit stays active after it ran, so that chalkd's try-restart runs it again. A change
          # of a link restarts it.
          dhcpRerunsOnChange =
            c.systemd.services.chalkos-chrony-dhcp.serviceConfig.RemainAfterExit
            && c.systemd.paths.chalkos-chrony-dhcp.pathConfig.Unit == "chalkos-chrony-dhcp-links.service"
            && lib.hasSuffix "systemctl restart chalkos-chrony-dhcp.service" c.systemd.services.chalkos-chrony-dhcp-links.serviceConfig.ExecStart;
          # Many links can change at once, for example when a CNI adds its interfaces at boot. That
          # starts the units more often than systemd's default limits allow, and none of the three
          # may fail because of it.
          dhcpUnlimited =
            c.systemd.paths.chalkos-chrony-dhcp.pathConfig.TriggerLimitIntervalSec == 0
            && c.systemd.services.chalkos-chrony-dhcp-links.startLimitIntervalSec == 0
            && c.systemd.services.chalkos-chrony-dhcp.startLimitIntervalSec == 0;
          chalkdHasChronyc = lib.elem c.services.chrony.package c.systemd.services.chalkd.path;
          # The effect chrony of the output chrony runs chalkd from chalkd's PATH. It does nothing
          # if chronyd is not running.
          reloadSources =
            (etcJSON "effects.json" c).chrony == {
              outputs = [ "chrony" ];
              kinds = [ ];
              run = [
                "chalkd"
                "chrony-reload-sources"
              ];
              reload = [ ];
              restart = [ ];
              start = false;
              when = "";
              hint = null;
            }
            && hasPackage "chalkd" c.systemd.services.chalkd.path;
          # chronyd checks the output chrony. The output's examples are tests of the image.
          output = {
            check = lib.hasInfix "/bin/chalkos-render check chrony /nix/store/" c.chalkos.outputs.chrony.check;
            tests = lib.filter (lib.hasPrefix "chrony-") (lib.attrNames c.chalkos.tests);
          };
          chalkdProtectsClock = c.systemd.services.chalkd.serviceConfig.ProtectClock;
        };
      in
      # The units are always present. TimeSync.spec.dhcp takes effect at runtime.
      summary w;
    expected = {
      chrony = true;
      timesyncd = false;
      servers = [ ];
      sourcedirs = [
        "sourcedir /run/chalkos/outputs/chrony"
        "sourcedir /run/chalkos/chrony-dhcp"
      ];
      dhcpPath = true;
      dhcpAtBoot = true;
      dhcpDir = true;
      dhcpGrant = [ "TimeSync" ];
      dhcpReadsConfig = true;
      dhcpRerunsOnChange = true;
      dhcpUnlimited = true;
      chalkdHasChronyc = true;
      reloadSources = true;
      output = {
        check = true;
        tests = [
          "chrony-empty"
          "chrony-servers"
        ];
      };
      chalkdProtectsClock = true;
    };
  };
  # Only the test image has chalkd's renewal hook.
  testRenewalHookOnTestImagesOnly = {
    expr =
      let
        hook = c: c.systemd.services.chalkd.environment ? CHALKD_TEST_RENEW_ON_APPLY_CONFIG;
      in
      {
        image = hook w;
        testImage = hook (worker [ ../../modules/testing/test-image.nix ]);
      };
    expected = {
      image = false;
      testImage = true;
    };
  };
  # The installer's image is built with the installer's modules.
  testInstallerModules = {
    expr =
      let
        i = mkInstaller {
          modules = [
            {
              systemd.network.networks."10-uplink" = {
                matchConfig.MACAddress = "52:54:00:12:34:56";
                address = [ "10.0.0.5/24" ];
              };
              chalkos.kernel.moduleGroups = [ "wireless" ];
            }
          ];
        };
        inherit (i.nixos) config;
      in
      {
        uplink = config.systemd.network.networks."10-uplink".matchConfig.MACAddress;
        wireless = lib.elem "wireless" config.chalkos.kernel.moduleGroups;
        image = i.drvPath == config.system.build.chalkosInstaller.drvPath;
      };
    expected = {
      uplink = "52:54:00:12:34:56";
      wireless = true;
      image = true;
    };
  };
  # When the installer boots from a CD-ROM, systemd's udev rules attach a loop device to it with
  # systemd-loop@.service, from systemd 261 on. The installer's partitions come from that device.
  #
  # The installer must not add a loop device with rules of its own. With two devices, dm-verity
  # could take the store from one and its hash tree from the other, and the ESP would then not
  # mount.
  testInstallerAttachesNoLoopDevice = {
    expr =
      let
        config = installer [ ];
      in
      {
        initrdRules = lib.hasInfix "losetup" config.boot.initrd.services.udev.rules;
        rules = lib.hasInfix "losetup" config.services.udev.extraRules;
        systemdLoop = lib.versionAtLeast config.boot.initrd.systemd.package.version "261";
      };
    expected = {
      initrdRules = false;
      rules = false;
      systemdLoop = true;
    };
  };
  # Of metal and kvm, only the kvm image runs the guest agent, and only under KVM.
  testPlatformImages = {
    expr =
      let
        i = workerImages;
        summary = c: {
          guestAgent = c.services.qemuGuest.enable;
          condition = c.systemd.services.qemu-guest-agent.unitConfig.ConditionVirtualization or null;
        };
      in
      {
        metal = summary i.worker-metal.nixos.config;
        kvm = summary i.worker-kvm.nixos.config;
      };
    expected = {
      metal = {
        guestAgent = false;
        condition = null;
      };
      kvm = {
        guestAgent = true;
        condition = "kvm";
      };
    };
  };
  # The differences on arm64: the serial port has another name, and the device trees are off because
  # they would add the kernel package to the system. The generic installer has no Raspberry Pi
  # drivers.
  testArm64 =
    let
      images = mkImages {
        system = "aarch64-linux";
        images = [
          {
            name = "node-metal";
            platform = "metal";
          }
          {
            name = "node-kvm";
            platform = "kvm";
          }
          {
            name = "node-own";
            platform = "own";
          }
        ];
      };
      of = f: lib.mapAttrs (_: i: f i.nixos.config) images;
    in
    {
      expr = {
        consoles = of (c: c.chalkos.consoles);
        deviceTree = of (c: c.hardware.deviceTree.enable);
        clock = of (c: lib.elem "ptp_kvm" c.system.build.chalkosKernelModules.names);
        installerDrivers = lib.intersectLists [
          "genet"
          "pcie_brcmstb"
          "sdhci_brcmstb"
        ] images.installer.nixos.config.boot.initrd.availableKernelModules;
      };
      expected =
        let
          screenLast = [
            "ttyAMA0,115200"
            "tty0"
          ];
          every = lib.genAttrs [
            "installer"
            "node-kvm"
            "node-metal"
            "node-own"
          ];
        in
        {
          consoles = every (_: screenLast) // {
            node-kvm = [ "ttyAMA0,115200" ];
          };
          deviceTree = every (_: false);
          clock = every (_: true);
          installerDrivers = [ ];
        };
    };
  # The Raspberry Pi 4 and its installer both need the board's drivers in the initrd. The installer
  # must not repartition its own medium, even on a board without a TPM.
  testRaspberryPi =
    let
      images = mkImages {
        system = "aarch64-linux";
        images = [
          {
            name = "raspberry-pi-4";
            platform = "raspberry-pi-4";
          }
        ];
      };
      node = images.raspberry-pi-4.nixos.config;
      install = images.installer.raspberryPi4.nixos.config;
      parts = node.systemd.repart.partitions;
      hasDrivers =
        c:
        lib.all
          (
            name:
            lib.elem name c.boot.initrd.availableKernelModules
            && lib.elem name c.system.build.chalkosKernelModules.names
          )
          [
            "uas"
            "usb_storage"
            "xhci_plat_hcd"
            "r8152"
            "genet"
            "broadcom"
          ];
    in
    {
      expr = {
        node =
          node.chalkos.platform.name == "raspberry-pi-4"
          && !node.hardware.deviceTree.enable
          && parts."20-store-a".Type == "usr-arm64"
          && parts."30-store-verity-b".Type == "usr-arm64-verity"
          && parts."50-state".Encrypt == "tpm2"
          && hasDrivers node;
        installer =
          install.chalkos.platform.name == null
          && !install.hardware.deviceTree.enable
          && !install.boot.initrd.systemd.repart.enable
          && hasDrivers install;
        boardInstaller =
          lib.isDerivation images.installer.raspberryPi4 && !(mkInstaller { }) ? raspberryPi4;
        wrongSystem =
          refuses "Raspberry Pi images require"
            (mkImage {
              name = "wrong-system";
              platform = "raspberry-pi-4";
            }).nixos.config;
      };
      expected = {
        node = true;
        installer = true;
        boardInstaller = true;
        wrongSystem = true;
      };
    };
  # The kernel's consoles:
  #
  # - metal, an unknown platform and the installer put the screen last. kvm only has the first
  #   serial port. An image or the installer may choose another order.
  # - Two plain lists conflict, and lib.mkForce overrides one.
  # - A console= in boot.kernelParams, an empty list and an entry that is not a device with options
  #   are refused.
  # - An entry may have several options, as for uart8250.
  testConsoles = {
    expr =
      let
        i = workerImages;
        esxi =
          (mkImage {
            name = "worker-esxi";
            platform = "esxi";
          }).nixos.config;
        serialLast = [
          "tty0"
          "ttyS0,115200"
        ];
        consoles = c: lib.filter (lib.hasPrefix "console=") c.boot.kernelParams;
        refused = refuses "boot.kernelParams holds console= entries of its own";
        # The worker on a platform r650, whose module sets a plain list of consoles, with the given
        # module of the image.
        onR650 =
          module:
          (mkImage {
            name = "worker-r650";
            platform = "r650";
            modules = [
              {
                chalkos.consoles = [
                  "ttyS1,115200"
                  "tty0"
                ];
              }
              module
            ];
          }).nixos.config;
      in
      {
        metal = consoles i.worker-metal.nixos.config;
        kvm = consoles i.worker-kvm.nixos.config;
        esxi = consoles esxi;
        installer = consoles i.installer.nixos.config;
        serialLast = consoles (worker [ { chalkos.consoles = serialLast; } ]);
        installerSerialLast = consoles (installer [ { chalkos.consoles = serialLast; } ]);
        stray = refused (worker [ { boot.kernelParams = [ "console=ttyS1,115200" ]; } ]);
        plain = refused w;
        empty = fails (worker [ { chalkos.consoles = [ ]; } ]).chalkos.consoles;
        notADevice = fails (worker [ { chalkos.consoles = [ "ttyS0 quiet" ]; } ]).chalkos.consoles;
        # Two plain lists conflict. lib.mkForce overrides the other one.
        twice = fails (onR650 { chalkos.consoles = serialLast; }).chalkos.consoles;
        forced = consoles (onR650 {
          chalkos.consoles = lib.mkForce serialLast;
        });
        uart = consoles (worker [
          {
            chalkos.consoles = [
              "uart8250,mmio32,0xfe215040"
              "tty0"
            ];
          }
        ]);
      };
    expected = {
      metal = [
        "console=ttyS0,115200"
        "console=tty0"
      ];
      kvm = [ "console=ttyS0,115200" ];
      esxi = [
        "console=ttyS0,115200"
        "console=tty0"
      ];
      installer = [
        "console=ttyS0,115200"
        "console=tty0"
      ];
      serialLast = [
        "console=tty0"
        "console=ttyS0,115200"
      ];
      installerSerialLast = [
        "console=tty0"
        "console=ttyS0,115200"
      ];
      stray = true;
      plain = false;
      empty = true;
      notADevice = true;
      twice = true;
      forced = [
        "console=tty0"
        "console=ttyS0,115200"
      ];
      uart = [
        "console=uart8250,mmio32,0xfe215040"
        "console=tty0"
      ];
    };
  };
  # /dev/console is the last kernel console. If it is tty0 or tty1 and the console runs on tty1,
  # chalkd's unit does not write to /dev/console, because its lines would run over the console. The
  # console shows the fingerprint and the addresses instead. In all other cases chalkd's lines go to
  # /dev/console.
  testChalkdOutput = {
    expr =
      let
        i = workerImages;
        output =
          c:
          lib.unique [
            c.systemd.services.chalkd.serviceConfig.StandardOutput
            c.systemd.services.chalkd.serviceConfig.StandardError
          ];
        on = consoles: output (worker [ { chalkos.consoles = consoles; } ]);
      in
      {
        metal = output i.worker-metal.nixos.config;
        kvm = output i.worker-kvm.nixos.config;
        installer = output i.installer.nixos.config;
        serialLast = on [
          "tty0"
          "ttyS0,115200"
        ];
        screenAlone = on [ "tty1" ];
        otherTerminal = on [
          "ttyS0,115200"
          "tty2"
        ];
        noConsole = output (worker [ { chalkos.console.enable = false; } ]);
      };
    expected = {
      metal = [ "journal" ];
      kvm = [ "journal+console" ];
      installer = [ "journal" ];
      serialLast = [ "journal+console" ];
      screenAlone = [ "journal" ];
      otherTerminal = [ "journal+console" ];
      noConsole = [ "journal+console" ];
    };
  };
  # If the last kernel console is a virtual terminal, chalkos-serial-log@ copies chalkd's lines from
  # the journal to each serial port of the list, such as ttyS*, ttyAMA* and hvc*. It does so whether
  # or not the console runs. A uart8250 entry has no device file, so it gets no copy.
  #
  # If a serial port is last, it gets the lines through /dev/console. The copy does not start on a
  # port without a UART.
  testSerialLog = {
    expr =
      let
        i = workerImages;
        copies = c: lib.filter (lib.hasPrefix "chalkos-serial-log@") c.systemd.targets.multi-user.wants;
        on = consoles: copies (worker [ { chalkos.consoles = consoles; } ]);
        unit = i.worker-metal.nixos.config.systemd.services."chalkos-serial-log@";
      in
      {
        metal = copies i.worker-metal.nixos.config;
        kvm = copies i.worker-kvm.nixos.config;
        installer = copies i.installer.nixos.config;
        serialLast = on [
          "tty0"
          "ttyS0,115200"
        ];
        twoPorts = on [
          "ttyS1,115200"
          "ttyS0"
          "tty0"
        ];
        screenAlone = on [ "tty0" ];
        noConsole = copies (worker [ { chalkos.console.enable = false; } ]);
        otherPorts = on [
          "ttyAMA0,115200"
          "hvc0"
          "uart8250,mmio32,0xfe215040"
          "tty1"
        ];
        unit = {
          condition = unit.unitConfig.ConditionPathExists;
          typeZero = lib.hasSuffix "/bin/grep -qsvx 0 /sys/class/tty/%i/type" unit.serviceConfig.ExecCondition;
          follows = lib.tail (lib.splitString " " unit.serviceConfig.ExecStart);
          inherit (unit.serviceConfig)
            StandardInput
            StandardOutput
            TTYPath
            TTYVHangup
            Restart
            CapabilityBoundingSet
            ;
        };
        noTemplate =
          (worker [ { chalkos.consoles = [ "ttyS0,115200" ]; } ]).systemd.services ? "chalkos-serial-log@";
      };
    expected = {
      metal = [ "chalkos-serial-log@ttyS0.service" ];
      kvm = [ ];
      installer = [ "chalkos-serial-log@ttyS0.service" ];
      serialLast = [ ];
      twoPorts = [
        "chalkos-serial-log@ttyS1.service"
        "chalkos-serial-log@ttyS0.service"
      ];
      screenAlone = [ ];
      noConsole = [ "chalkos-serial-log@ttyS0.service" ];
      otherPorts = [
        "chalkos-serial-log@ttyAMA0.service"
        "chalkos-serial-log@hvc0.service"
      ];
      unit = {
        condition = "/sys/class/tty/%i";
        typeZero = true;
        follows = [
          "--follow"
          "--boot"
          "--lines=all"
          "--no-pager"
          "--output=cat"
          "--cursor-file=/run/chalkos-serial-log/%i.cursor"
          "_SYSTEMD_UNIT=chalkd.service"
        ];
        StandardInput = "null";
        StandardOutput = "tty";
        TTYPath = "/dev/%i";
        TTYVHangup = false;
        Restart = "always";
        CapabilityBoundingSet = "";
      };
      noTemplate = false;
    };
  };
  # The guest agent answers the host's questions about the node and shuts it down. It runs no other
  # commands and accesses no files for the host.
  #
  # For a shutdown it runs systemd's commands from /sbin, which is a read-only tmpfs of the unit. In
  # an image with links below /usr, /sbin would otherwise lead to /usr/sbin.
  testGuestAgentRestricted =
    let
      config = workerImages.worker-kvm.nixos.config;
      service = config.systemd.services.qemu-guest-agent.serviceConfig;
    in
    {
      expr = {
        rpcs = lib.splitString "," (lib.head (builtins.match ".*--allow-rpcs=([^ ]*).*" service.ExecStart));
        sbin = service.BindReadOnlyPaths or [ ];
        sbinTmpfs = service.TemporaryFileSystem or null;
      };
      expected = {
        rpcs = [
          "guest-sync-delimited"
          "guest-sync"
          "guest-ping"
          "guest-info"
          "guest-get-osinfo"
          "guest-get-host-name"
          "guest-get-time"
          "guest-get-timezone"
          "guest-network-get-interfaces"
          "guest-shutdown"
        ];
        sbin = map (b: "${config.systemd.package}/bin/${b}:/sbin/${b}") [
          "poweroff"
          "halt"
          "reboot"
          "shutdown"
        ];
        sbinTmpfs = "/sbin:ro";
      };
    };
  # A kvm image finds its disks at boot, because the initrd loads virtio's PCI, block and SCSI
  # drivers. The nodes of the lab template run this image. A metal image does not list them, because
  # real machines have no virtio disks.
  testKvmInitrdVirtio = {
    expr =
      let
        i = workerImages;
        virtio =
          platform:
          lib.sort lib.lessThan (
            lib.unique (
              lib.filter (lib.hasPrefix "virtio")
                i."worker-${platform}".nixos.config.boot.initrd.availableKernelModules
            )
          );
      in
      {
        kvm = virtio "kvm";
        metal = virtio "metal";
      };
    expected =
      let
        drivers = [
          "virtio_blk"
          "virtio_pci"
          "virtio_scsi"
        ];
      in
      {
        kvm = drivers;
        metal = [ ];
      };
  };
  # A platform that chalkos has no modules for only has the image's modules.
  #
  # An image overrides a value of its platform's modules by priority, not by module order. It uses
  # lib.mkForce for a plain value, and lib.mkOverride below 50 for one that the platform forces,
  # such as the guest agent's ExecStart on kvm. Lists are merged.
  testCustomPlatform = {
    expr =
      let
        esxi =
          (mkImage {
            name = "worker-esxi";
            platform = "esxi";
            modules = [ { services.openssh.enable = true; } ];
          }).nixos.config;
        kvm =
          (mkImage {
            name = "worker-kvm";
            platform = "kvm";
            modules = [
              {
                boot.kernelParams = [ "image" ];
                systemd.services.qemu-guest-agent.serviceConfig.ExecStart = lib.mkOverride 49 "image-agent";
              }
            ];
          }).nixos.config;
      in
      {
        esxi = esxi.services.openssh.enable;
        esxiPlatform = esxi.system.nixos.extraOSReleaseArgs.CHALKOS_PLATFORM;
        kvm = kvm.services.openssh.enable;
        kernelParams = lib.sort lib.lessThan (
          lib.filter (p: p == "image" || p == "console=ttyS0,115200") kvm.boot.kernelParams
        );
        agent = kvm.systemd.services.qemu-guest-agent.serviceConfig.ExecStart;
      };
    expected = {
      esxi = true;
      esxiPlatform = "esxi";
      kvm = false;
      kernelParams = [
        "console=ttyS0,115200"
        "image"
      ];
      agent = "image-agent";
    };
  };
  # The installer always runs chalkd in installer mode and belongs to no platform. Modules that
  # change this fail the build.
  testInstallerEssentials =
    let
      build = modules: (installer modules).system.build.chalkosInstaller.drvPath;
    in
    {
      expr = {
        chalkd = fails (build [ { systemd.services.chalkd.enable = false; } ]);
        mode = fails (build [
          { systemd.services.chalkd.environment.CHALKD_INSTALLER = lib.mkForce "0"; }
        ]);
        platform = fails (build [ { chalkos.platform.name = "kvm"; } ]);
      };
      expected = {
        chalkd = true;
        mode = true;
        platform = true;
      };
    };
  testStateHasItsOwnPartitionType = {
    expr = w.systemd.repart.partitions."50-state".Type;
    expected = "480b7842-1236-1abb-0339-e5503b43122a";
  };
  # An image has the base groups of kernel modules and what its modules add. This filtered tree is
  # the image's only one. It also contains the modules of boot.extraModulePackages, and with
  # allModules every module of the kernel.
  #
  # The initrd takes its modules from the same tree, and the tree must contain every module that the
  # image loads. The build check kernel-modules runs the filter and the check.
  testKernelModules = {
    expr =
      let
        c = w;
        gpu = worker [
          {
            chalkos.kernel.moduleGroups = [ "gpu" ];
            chalkos.kernel.extraModules = [ "kvm_amd" ];
          }
        ];
        all = worker [ { chalkos.kernel.allModules = true; } ];
        extraPackage = worker [
          (
            { config, ... }:
            {
              boot.extraModulePackages = [ config.boot.kernelPackages.v4l2loopback ];
            }
          )
        ];
        tree = c: c.system.build.chalkosKernelModules;
        check = c.system.build.chalkosKernelModulesCheck;
        loaded = lib.splitString "\n" check.loaded;
      in
      {
        groups = lib.sort lib.lessThan (lib.unique c.chalkos.kernel.moduleGroups);
        gpuDirectory = map (c: lib.elem "drivers/gpu" (tree c).directories) [
          c
          gpu
        ];
        extra = lib.elem "kvm_amd" (tree gpu).names;
        # The image's module tree only consists of the filtered tree, without the kernel's own tree
        # or the packages of out-of-tree modules.
        filtered =
          map (c: (tree c) ? directories && map toString c.system.modulesTree.paths == [ "${tree c}" ])
            [
              c
              extraPackage
              all
            ];
        extras =
          map toString (tree extraPackage).extras == [
            "${extraPackage.boot.kernelPackages.v4l2loopback}"
          ];
        all = (tree all).directories;
        loadsChecked = lib.all (m: lib.elem m loaded) (
          c.boot.kernelModules ++ c.boot.initrd.kernelModules ++ c.boot.initrd.availableKernelModules
        );
      };
    expected = {
      groups = [
        "filesystems"
        "firewall"
        "network"
        "platform"
        "storage"
        "virtualisation"
      ];
      gpuDirectory = [
        false
        true
      ];
      extra = true;
      filtered = [
        true
        true
        true
      ];
      extras = true;
      all = [ "." ];
      loadsChecked = true;
    };
  };
  # Each group of kernel modules is declared by the module that needs it. Every image has the group
  # of the base firewall. An undeclared group is refused.
  testKernelModuleGroups = {
    expr = {
      groups = lib.sort lib.lessThan (lib.unique w.chalkos.kernel.moduleGroups);
      firewall = w.chalkos.kernel.groups.firewall.directories;
      unknownTree =
        (builtins.tryEval
          (worker [ { chalkos.kernel.moduleGroups = [ "chalkos-nothing" ]; } ])
          .system.build.chalkosKernelModules.drvPath
        ).success;
    };
    expected = {
      groups = [
        "filesystems"
        "firewall"
        "network"
        "platform"
        "storage"
        "virtualisation"
      ];
      firewall = [
        "net/netfilter"
        "net/ipv4/netfilter"
        "net/ipv6/netfilter"
      ];
      unknownTree = false;
    };
  };
  # Nodes have xfsprogs without xfs_scrub, which they never run, and without the python and ICU it
  # needs.
  testTrimmedTools = {
    expr =
      let
        xfsprogs = lib.findFirst (p: lib.getName p == "xfsprogs") null w.systemd.services.chalkd.path;
      in
      {
        scrub = lib.elem "--enable-scrub=no" xfsprogs.configureFlags;
        python = hasPackage "python3" xfsprogs.buildInputs;
        icu = hasPackage "icu4c" (
          xfsprogs.buildInputs ++ xfsprogs.propagatedBuildInputs ++ xfsprogs.nativeBuildInputs
        );
        # NixOS would otherwise generate a unit xfs_scrub_all with only a PATH.
        scrubUnit = lib.elem "xfs_scrub_all.service" w.systemd.suppressedSystemUnits;
      };
    expected = {
      scrub = true;
      python = false;
      icu = false;
      scrubUnit = true;
    };
  };
  # chalkos-node-addresses.target is reached after network-online.target, and after the units of
  # extensions that add addresses.
  testNodeAddressesTarget = {
    expr =
      let
        # An extension that announces addresses, like a BGP daemon.
        announcer = {
          systemd.services.announcer = {
            before = [ "chalkos-node-addresses.target" ];
            wantedBy = [ "chalkos-node-addresses.target" ];
            serviceConfig.ExecStart = "/bin/true";
          };
        };
        config = worker [ announcer ];
        target = config.systemd.targets.chalkos-node-addresses;
      in
      {
        targetAfter = target.after;
        targetWants = target.wants;
        extension =
          lib.elem "chalkos-node-addresses.target"
            config.systemd.units."announcer.service".wantedBy;
        # The unit is ordered before the target, so units after the target see its addresses.
        extensionBefore =
          lib.hasInfix "\nBefore=chalkos-node-addresses.target\n"
            config.systemd.units."announcer.service".text;
      };
    expected = {
      targetAfter = [ "network-online.target" ];
      targetWants = [ "network-online.target" ];
      extension = true;
      extensionBefore = true;
    };
  };
  # An image describes itself in os-release, with an empty IMAGE_VERSION. The build labels its store
  # partitions without a version. chalkosImage later relabels slot A by the root hash.
  testImageDescribesItself = {
    expr =
      let
        c = worker [ { chalkos.upgrade.bootTries = 1; } ];
      in
      {
        osRelease = lib.filterAttrs (
          k: _: lib.hasPrefix "CHALKOS_" k || k == "IMAGE_VERSION"
        ) c.system.nixos.extraOSReleaseArgs;
        labels = map (p: p.repartConfig.Label) [
          c.image.repart.partitions."10-store-verity"
          c.image.repart.partitions."20-store"
        ];
      };
    expected = {
      osRelease = {
        IMAGE_VERSION = "";
        CHALKOS_IMAGE = "worker-metal";
        CHALKOS_PLATFORM = "metal";
        CHALKOS_BOOT_TRIES = "1";
      };
      labels = [
        "store-verity"
        "store"
      ];
    };
  };
  # When the boot loader counts a boot, the boot is only blessed after the health check passes
  # within the image's timeout.
  testHealthGate = {
    expr =
      let
        config = worker [ { chalkos.upgrade.healthTimeout = 30; } ];
        health = config.systemd.services.chalkos-health;
      in
      {
        inherit (health) requiredBy before;
        wait = lib.hasSuffix "/bin/chalkd health --wait 30" health.serviceConfig.ExecStart;
        timeout = health.serviceConfig.TimeoutStartSec;
        bless = config.systemd.units ? "systemd-bless-boot.service";
      };
    expected = {
      requiredBy = [ "boot-complete.target" ];
      before = [ "boot-complete.target" ];
      wait = true;
      timeout = 90;
      bless = true;
    };
  };
  # chalkd confirms the trial of a config with the same health check as the boot, so it must ignore
  # the same units. If the image ignores none, the variable is not set.
  testHealthIgnoreUnitsReachChalkd = {
    expr =
      let
        environment = c: c.systemd.services.chalkd.environment;
        ignoring = worker [
          {
            chalkos.upgrade.healthIgnoreUnits = [
              "a.service"
              "b.service"
            ];
          }
        ];
      in
      {
        units = (environment ignoring).CHALKD_HEALTH_IGNORE_UNITS or null;
        none = (environment w) ? CHALKD_HEALTH_IGNORE_UNITS;
      };
    expected = {
      units = "a.service b.service";
      none = false;
    };
  };
  # The boot's health check and chalkd both get the units that an image requires. A unit that the
  # image does not define is refused.
  testHealthUnits = {
    expr =
      let
        requiring = worker [
          {
            systemd.services.acme-agent.serviceConfig.ExecStart = "/bin/true";
            chalkos.upgrade.healthUnits = [ "acme-agent.service" ];
          }
        ];
      in
      {
        env = requiring.systemd.services.chalkd.environment.CHALKD_HEALTH_REQUIRE_UNITS or null;
        check = lib.hasInfix "--require-unit acme-agent.service" requiring.systemd.services.chalkos-health.serviceConfig.ExecStart;
        unknown = refuses "names nope.service, which the image defines no unit of" (worker [
          { chalkos.upgrade.healthUnits = [ "nope.service" ]; }
        ]);
      };
    expected = {
      env = "acme-agent.service";
      check = true;
      unknown = true;
    };
  };
  # chalkd's status reports a boot as settled once the image's health timeout has passed since the
  # boot started, so chalkd needs the timeout.
  testHealthTimeoutReachesChalkd = {
    expr =
      let
        timeout = c: c.systemd.services.chalkd.environment.CHALKD_HEALTH_TIMEOUT or null;
      in
      {
        default = timeout w;
        set = timeout (worker [ { chalkos.upgrade.healthTimeout = 30; } ]);
      };
    expected = {
      default = "300";
      set = "30";
    };
  };
  # An image has no version, because chalkos orders boot entries by generation. A node image or
  # installer that sets system.image.version fails to build.
  #
  # The os-release in the UKI has an empty IMAGE_VERSION. Without it, systemd-boot would order
  # entries by VERSION.
  #
  # The UKI is built as chalkos.efi and the image as chalkos.raw. The image's ESP has the UKI as the
  # first generation.
  testImageHasNoVersion = {
    expr =
      let
        refused = refuses "chalkos orders boot entries by generation";
        node = w;
        osReleaseLines =
          c:
          lib.filter (l: lib.hasPrefix "IMAGE_" l || lib.hasPrefix "CHALKOS_" l) (
            lib.splitString "\n" c.environment.etc."os-release".text
          );
      in
      {
        node = refused (worker [ { system.image.version = "0.2.0"; } ]);
        installer = refused (installer [ { system.image.version = "0.2.0"; } ]);
        default = refused node || refused (installer [ ]);
        # The text of the os-release file that the UKI embeds. Reading .osrel from the built UKI
        # would require building the system during evaluation.
        osRelease = osReleaseLines node;
        installerOSRelease = osReleaseLines (installer [ ]);
        ukiOSRelease = node.boot.uki.settings.UKI.OSRelease == "@${node.system.build.etc}/etc/os-release";
        inherit (node.system.boot.loader) ukiFile;
        inherit (node.image) fileName;
        inherit (node.image.repart.verityStore) ukiPath;
        installerFile = (installer [ ]).image.fileName;
        installerUKIPath = (installer [ ]).image.repart.verityStore.ukiPath;
      };
    expected = {
      node = true;
      installer = true;
      default = false;
      osRelease = [
        "CHALKOS_BOOT_TRIES=3"
        "CHALKOS_IMAGE=\"worker-metal\""
        "CHALKOS_PLATFORM=metal"
        "IMAGE_ID=chalkos"
        "IMAGE_VERSION=\"\""
      ];
      installerOSRelease = [
        "CHALKOS_BOOT_TRIES=3"
        "IMAGE_ID=\"chalkos-installer\""
        "IMAGE_VERSION=\"\""
      ];
      ukiOSRelease = true;
      ukiFile = "chalkos.efi";
      fileName = "chalkos.raw";
      ukiPath = "/EFI/Linux/chalkos_1.efi";
      installerFile = "chalkos-installer.raw";
      installerUKIPath = "/EFI/Linux/chalkos-installer_1.efi";
    };
  };
  # The image ID is part of the names of the UKIs' boot entries. It may only contain lower-case
  # letters, digits, ".", "_" and "-", or a node image or installer fails to build. systemd-boot
  # only lowercases the IDs of uncounted entries, and a "+" starts the tries counter.
  testImageIDShape = {
    expr =
      let
        refused = refuses "system.image.id must consist of lower-case letters";
        id = id: worker [ { system.image.id = lib.mkForce id; } ];
      in
      {
        default = refused w || refused (installer [ ]);
        allowed = refused (id "chalkos.lab_2-x");
        upper = refused (id "Chalkos");
        plus = refused (id "chalkos+1");
        space = refused (id "chalk os");
        empty = refused (id "");
        installer = refused (installer [ { system.image.id = lib.mkForce "chalkos+installer"; } ]);
      };
    expected = {
      default = false;
      allowed = false;
      upper = true;
      plus = true;
      space = true;
      empty = true;
      installer = true;
    };
  };
  # mkImages passes its revision and tag to every image and the installer. They are only used in
  # metadata.json and the annotations of the image's manifest. The store, and therefore the root
  # hash, is the same without them. Both default to null.
  testMkImagesPassesProvenance = {
    expr =
      let
        node = {
          name = "node-metal";
          platform = "metal";
        };
        given = mkImages {
          revision = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678";
          tag = "v1.5.0";
          images = [ node ];
        };
        none = mkImage node;
      in
      {
        given = lib.mapAttrs (_: i: i.nixos.config.chalkos.provenance) given;
        none = none.nixos.config.chalkos.provenance;
        sameStore =
          given.node-metal.nixos.config.system.build.toplevel.drvPath
          == none.nixos.config.system.build.toplevel.drvPath;
        mistyped = fails (mkImage (node // { revision = 1; })).nixos.config.chalkos.provenance;
        annotations = given.node-metal.nixos.config.chalkos.imageDirectory.annotations;
        noAnnotations = none.nixos.config.chalkos.imageDirectory.annotations;
      };
    expected = {
      annotations = {
        "org.opencontainers.image.revision" = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678";
        "org.opencontainers.image.version" = "v1.5.0";
      };
      noAnnotations = { };
      given = {
        installer = {
          revision = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678";
          tag = "v1.5.0";
        };
        node-metal = {
          revision = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678";
          tag = "v1.5.0";
        };
      };
      none = {
        revision = null;
        tag = null;
      };
      sameStore = true;
      mistyped = true;
    };
  };
  # systemd-repart cannot format a vfat ESP smaller than 260 MiB, so a smaller size is refused.
  testESPMinimum = {
    expr = lib.genAttrs [
      "260M"
      "266240K"
      "0.25G"
      "a lot"
    ] (size: lib.all (a: a.assertion) (worker [ { chalkos.disk.espSize = size; } ]).assertions);
    expected = {
      "260M" = true;
      "266240K" = true;
      "0.25G" = false;
      "a lot" = false;
    };
  };
  # systemd-repart makes a new LUKS2-encrypted ext4 partition at least 64 MiB large, so a smaller
  # STATE is refused.
  testStateMinimum = {
    expr = lib.genAttrs [
      "64M"
      "65536K"
      "63M"
      "a lot"
    ] (size: lib.all (a: a.assertion) (worker [ { chalkos.disk.stateSize = size; } ]).assertions);
    expected = {
      "64M" = true;
      "65536K" = true;
      "63M" = false;
      "a lot" = false;
    };
  };
  # The ESP is mounted at /efi on demand. Upgrades write UKIs there, systemd-bless-boot renames
  # them, and systemd-boot-random-seed.service refreshes the boot loader's seed.
  testESPMount = {
    expr =
      let
        c = w;
      in
      {
        inherit (c.fileSystems."/efi") device fsType options;
        seed = c.systemd.services.systemd-boot-random-seed.environment.SYSTEMD_ESP_PATH;
        bless = c.systemd.services.systemd-bless-boot.environment.SYSTEMD_ESP_PATH;
      };
    expected = {
      device = "/dev/disk/chalk-boot/esp";
      fsType = "vfat";
      options = [
        "fmask=0177"
        "dmask=0077"
        "noexec"
        "nosuid"
        "nodev"
        "nofail"
        "x-systemd.automount"
        "x-systemd.idle-timeout=1min"
      ];
      seed = "/efi";
      bless = "/efi";
    };
  };
  # The build of an image checks that an upgrade has room. The store must fit in a slot and its hash
  # tree in the slot's verity partition. The ESP must have room for three UKIs: those of both slots
  # and that of an upgrade. The installer is never upgraded, so its ESP only needs room for one.
  testImageFitCheck = {
    expr =
      let
        i = workerImages;
        summary = fits: {
          inherit (fits)
            ukis
            storeSize
            storeVeritySize
            espSize
            ;
        };
      in
      {
        image = summary i.worker-metal.fits;
        installer = summary i.installer.fits;
      };
    expected = {
      image = {
        ukis = 3;
        storeSize = "3G";
        storeVeritySize = "128M";
        espSize = "1G";
      };
      installer = {
        ukis = 1;
        storeSize = "-";
        storeVeritySize = "-";
        espSize = "260M";
      };
    };
  };
  # The kernel and the initrd are in the UKI, and the store only has the kernel modules. nixos-init
  # reads the bootspec in the initrd, so the bootspec is still written, but without the initrd and
  # with another path for the kernel.
  testStoreLeavesOutKernelAndInitrd = {
    expr =
      let
        c = w;
        forbidden =
          path: lib.any (r: builtins.match r "${path}" != null) c.system.forbiddenDependenciesRegexes;
      in
      {
        kernel = forbidden c.boot.kernelPackages.kernel;
        initrd = forbidden c.system.build.initialRamdisk;
        modules = forbidden c.system.modulesTree;
        bootspec = map (s: lib.hasInfix s c.boot.bootspec.writer) [
          "/boot.json"
          "del(.initrd) | .kernel = $kernel"
        ];
      };
    expected = {
      kernel = true;
      initrd = true;
      modules = false;
      bootspec = [
        true
        true
      ];
    };
  };
  # Images run nixos-init in place of NixOS's activation script in bash. They have no /bin/sh or
  # /usr/bin/env, even with the debug tools. The initrd has no shell, and the system path only has
  # one with the debug tools.
  #
  # The build refuses the store path of a shell, but not that of bash-completion. The debug tools
  # and chalkos.shell.allow permit shells. The NixOS firewall stays on, although nixpkgs's bashless
  # profile would turn it off.
  testNoShell = {
    expr =
      let
        forbidden =
          c: path: lib.any (r: builtins.match "(${r}).*" path != null) c.system.forbiddenDependenciesRegexes;
        shell = c: {
          nixosInit = c.system.nixos-init.enable;
          activatable = c.system.activatable;
          binsh = c.environment.binsh;
          usrbinenv = c.environment.usrbinenv;
          initrdShell = c.boot.initrd.systemd.shell.enable;
          shutdownShell = c.systemd.shutdownRamfs.shell.enable;
          bash = lib.elem "bash-interactive" (map lib.getName c.environment.systemPackages);
          forbidden = map (forbidden c) [
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-bash-5.3p15"
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-bash-interactive-5.3p15-man"
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-busybox-1.37.0"
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-busybox-static-1.0"
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-toybox-0.8.13"
            "${builtins.storeDir}/0123456789abcdfghijklmnpqrsvwxyz-bash-completion-2.16.0"
          ];
        };
        c = worker [ ];
      in
      {
        worker = shell c;
        debug = shell (worker [ { chalkos.debug.tools = true; } ]);
        allowed = (shell (worker [ { chalkos.shell.allow = true; } ])).forbidden;
        firewall = c.networking.firewall.enable && c.networking.nftables.tables ? nixos-fw;
      };
    expected =
      let
        none = {
          nixosInit = true;
          activatable = false;
          binsh = null;
          usrbinenv = null;
          initrdShell = false;
          shutdownShell = false;
          bash = false;
          forbidden = shellsForbidden;
        };
        shellsForbidden = [
          true
          true
          true
          true
          true
          false
        ];
        noneForbidden = [
          false
          false
          false
          false
          false
          false
        ];
      in
      {
        worker = none;
        debug = none // {
          bash = true;
          forbidden = noneForbidden;
        };
        allowed = noneForbidden;
        firewall = true;
      };
  };
  # With btrfs support, the system, the initrd and chalkd's path have a copy of btrfs-progs without
  # fsck.btrfs, so that it passes the no-shell check.
  testBtrfsProgs = {
    expr =
      let
        c = worker [ ];
        copy = lib.findFirst (p: lib.getName p == "btrfs-progs") null c.system.fsPackages;
      in
      {
        copied = copy != null && copy.drvPath != pkgs.btrfs-progs.drvPath;
        initrd = lib.elem copy c.boot.initrd.systemd.initrdBin;
        chalkd = lib.elem copy c.systemd.services.chalkd.path;
      };
    expected = {
      copied = true;
      initrd = true;
      chalkd = true;
    };
  };
  # The system path has what the image's modules add, such as the mount helpers that util-linux
  # looks up there. It has none of NixOS's default packages. The debug tools add a shell and its
  # tools. Units declare their own tools.
  testSystemPath = {
    expr =
      let
        names = c: map lib.getName c.environment.systemPackages;
        # The packages that the modules add to the worker's system path.
        added = modules: lib.sort lib.lessThan (lib.subtractLists (names w) (names (worker modules)));
        c = w;
      in
      {
        imageAdds = added [ ({ pkgs, ... }: { environment.systemPackages = [ pkgs.hello ]; }) ];
        nixosDefaults = lib.intersectLists [
          "nano"
          "sudo"
          "openssh"
          "coreutils-full"
          "bind"
          "host"
          "perl"
          "rsync"
          "strace"
        ] (names c);
        nfs = lib.elem "nfs-utils" (names (worker [ { boot.supportedFilesystems.nfs = true; } ]));
        debug = added [ { chalkos.debug.tools = true; } ];
        # D-Bus finds systemd's services and policies through the system path.
        dbus = lib.elem c.system.path c.services.dbus.packages && lib.elem "systemd" (names c);
        locales = c.i18n.supportedLocales;
        chalkd = lib.sort lib.lessThan (map lib.getName c.systemd.services.chalkd.path);
      };
    expected = {
      imageAdds = [ "hello" ];
      nixosDefaults = [ ];
      nfs = true;
      debug = [
        "bash-interactive"
        "coreutils"
        "findutils"
        "gnugrep"
        "gnused"
        "iproute2"
        "procps"
        "util-linux"
      ];
      locales = [ "C.UTF-8/UTF-8" ];
      dbus = true;
      chalkd = [
        "btrfs-progs"
        "chalkd"
        "chrony"
        "coreutils"
        "cryptsetup"
        "dosfstools"
        "e2fsprogs"
        "efibootmgr"
        "findutils"
        "gnugrep"
        "gnused"
        "systemd"
        "systemd"
        "util-linux"
        "xfsprogs"
      ];
    };
  };

  # A diagnostic that chalkd could not run fails the image's build. The message contains the
  # option's name.
  testDiagnosticsRefuseWhatChalkdCannotRun =
    let
      ip = "${pkgs.iproute2}/bin/ip";
      # The messages of the failed assertions about chalkos.diagnostics in an image with the
      # diagnostics d.
      refusals =
        d:
        lib.filter (lib.hasPrefix "chalkos.diagnostics.") (
          map (a: a.message) (
            lib.filter (a: !a.assertion) (worker [ { chalkos.diagnostics = d; } ]).assertions
          )
        );
      plain = {
        description = "A test.";
        role = "reader";
        command = [ ip ];
      };
      # route returns the refusals of a diagnostic named route with the given attributes.
      # inNamespace does the same for one in the network namespace ns-{name}.
      route = attrs: refusals { route = plain // attrs; };
      inNamespace =
        attrs: refusals { in-namespace = plain // { networkNamespace = "ns-{name}"; } // attrs; };
      table = {
        type = "pattern";
        regex = "^[a-z]+$";
        description = "A table.";
      };
    in
    {
      expr = {
        accepted = route {
          command = [
            ip
            "route"
            "get"
            "{address}"
          ];
          parameters.address = {
            type = "address";
            description = "An address.";
          };
        };
        name = refusals { Route_Get = plain; };
        program = route {
          command = [
            "ip"
            "route"
          ];
        };
        placeholder = route {
          command = [
            ip
            "{address}"
          ];
        };
        parameter = route { parameters.table = table; };
        parameterName = route {
          command = [
            ip
            "{Table}"
          ];
          parameters.Table = table;
        };
        optionalDefault = route {
          command = [
            ip
            "{table}"
          ];
          parameters.table = table // {
            optional = true;
            default = "main";
          };
        };
        group = route { groups = [ "chalkos-no-such-group" ]; };
        groupForm = route { groups = [ "Wheel" ]; };
        longName = refusals { ${lib.strings.replicate 65 "a"} = plain; };
        longTimeout = route { timeout = "601s"; };
        longestTimeout = route { timeout = "10m"; };
        namespace = inNamespace { parameters.name = table; };
        namespaceOptional = inNamespace {
          parameters.name = table // {
            optional = true;
          };
        };
        namespaceParameter = inNamespace { };
        # A parameter adds at least one character to the namespace's name.
        namespaceLongest = inNamespace {
          networkNamespace = "${lib.strings.replicate 254 "a"}{name}";
          parameters.name = table;
        };
        namespaceLong = inNamespace {
          networkNamespace = "${lib.strings.replicate 255 "a"}{name}";
          parameters.name = table;
        };
      };
      expected = {
        accepted = [ ];
        name = [ "chalkos.diagnostics.Route_Get: the name is not of the form [a-z][a-z0-9-]*" ];
        program = [
          "chalkos.diagnostics.route.command: its first argument, ip, is no program of the image's store"
        ];
        placeholder = [
          "chalkos.diagnostics.route: the command or networkNamespace names {address}, which is no parameter"
        ];
        parameter = [ "chalkos.diagnostics.route.parameters.table: the command names no {table}" ];
        parameterName = [
          "chalkos.diagnostics.route.parameters.Table: the command names no {Table}"
          "chalkos.diagnostics.route.parameters.Table: the name is not of the form [a-z][a-z0-9-]*"
        ];
        optionalDefault = [
          "chalkos.diagnostics.route.parameters.table: it is optional and has a default; a default fills the arguments that name it, optional drops them"
        ];
        group = [ "chalkos.diagnostics.route.groups: the image has no group chalkos-no-such-group" ];
        groupForm = [
          "chalkos.diagnostics.route.groups: Wheel is not of the form [a-z_][a-z0-9_-]*"
          "chalkos.diagnostics.route.groups: the image has no group Wheel"
        ];
        longName = [
          "chalkos.diagnostics.${lib.strings.replicate 65 "a"}: the name is longer than 64 characters"
        ];
        longTimeout = [ "chalkos.diagnostics.route.timeout: 601s is longer than 10m" ];
        longestTimeout = [ ];
        namespace = [ ];
        namespaceOptional = [
          "chalkos.diagnostics.in-namespace.parameters.name: networkNamespace names it, so it is not optional"
        ];
        namespaceParameter = [
          "chalkos.diagnostics.in-namespace: the command or networkNamespace names {name}, which is no parameter"
        ];
        namespaceLongest = [ ];
        namespaceLong = [
          "chalkos.diagnostics.in-namespace.networkNamespace: it is longer than 255 characters, each parameter counted as one"
        ];
      };
    };
  # The image writes its diagnostics to /etc/chalkos/diagnostics.json for chalkd and to system.build
  # for chalkos-rules, with the same content. A missing default or regex is an empty string.
  testDiagnosticsReachChalkd =
    let
      c = worker [
        (
          { pkgs, ... }:
          {
            chalkos.diagnostics.mine = {
              description = "A test.";
              command = [
                "${pkgs.iproute2}/bin/ip"
                "-json"
                "route"
                "show"
                "table"
                "{table}"
              ];
              parameters.table = {
                type = "int";
                min = 1;
                max = 254;
                default = "254";
                description = "A table.";
              };
              role = "reader";
              timeout = "5s";
            };
          }
        )
      ];
      etc = etcJSON "diagnostics.json" c;
      # writeText keeps its text as an attribute, so reading it needs no build during evaluation.
      build = builtins.fromJSON (
        builtins.unsafeDiscardStringContext c.system.build.chalkosDiagnostics.text
      );
      mine = etc.mine // {
        command = lib.tail etc.mine.command;
      };
    in
    {
      expr = {
        inherit mine;
        same = etc == build;
      };
      expected = {
        mine = {
          description = "A test.";
          command = [
            "-json"
            "route"
            "show"
            "table"
            "{table}"
          ];
          parameters.table = {
            type = "int";
            description = "A table.";
            optional = false;
            default = "254";
            min = 1;
            max = 254;
            values = [ ];
            regex = "";
          };
          role = "reader";
          timeout = "5s";
          capabilities = [ ];
          groups = [ ];
          networkNamespace = "";
        };
        same = true;
      };
    };
  # A diagnostic's network namespace is a name below /run/netns. The type refuses a slash, a space
  # and a name that starts with "." or "-", so the path cannot leave that directory.
  testDiagnosticNamespaceStaysBelowTheDirectory =
    let
      accepts =
        ns:
        (builtins.tryEval (
          builtins.unsafeDiscardStringContext
            (worker [
              (
                { pkgs, ... }:
                {
                  chalkos.diagnostics.in-namespace = {
                    description = "A test.";
                    command = [ "${pkgs.iproute2}/bin/ip" ];
                    networkNamespace = ns;
                  };
                }
              )
            ]).environment.etc."chalkos/diagnostics.json".text
        )).success;
    in
    {
      expr = map accepts [
        "inner-a.b_c"
        "_x"
        ".."
        "."
        ".x"
        "-x"
        "a/b"
        "../x"
        "a b"
        ""
      ];
      expected = [
        true
        true
        false
        false
        false
        false
        false
        false
        false
        false
      ];
    };
  # Every image and the installer have the base diagnostics, and each runs a program from the store.
  # ip comes from a build with only ip, which keeps iproute2's other tools and arpd's Berkeley DB
  # out of the images.
  testBaseDiagnostics =
    let
      node = etcJSON "diagnostics.json" w;
      inInstaller = etcJSON "diagnostics.json" (installer [ ]);
      names = [
        "addresses"
        "dns-query"
        "ip-rules"
        "links"
        "neighbours"
        "nft-ruleset"
        "ping"
        "route-get"
        "routes"
        "tcp-connect"
      ];
    in
    {
      expr = {
        names = lib.attrNames node;
        installer = lib.attrNames inInstaller;
        inStore = lib.all (d: lib.hasPrefix "/nix/store/" (lib.head d.command)) (lib.attrValues node);
        ip = lib.hasSuffix "-iproute2-ip-${pkgs.iproute2.version}/bin/ip" (lib.head node.route-get.command);
        tcpConnect = {
          program = lib.hasSuffix "/bin/chalkd" (lib.head node.tcp-connect.command);
          arguments = lib.tail node.tcp-connect.command;
        };
      };
      expected = {
        inherit names;
        installer = names;
        inStore = true;
        ip = true;
        tcpConnect = {
          program = true;
          arguments = [
            "tcp-connect"
            "{address}"
            "{port}"
          ];
        };
      };
    };
  # Every image and the installer run the console with its actions on tty1 in place of the getty. An
  # image can turn off only the actions, or the whole console. Without the console, the getty and
  # the kernel's own console log level come back. chalkd and the console read both settings from
  # their units' environments.
  testConsole = {
    expr =
      let
        env = c: {
          console = c.systemd.services.chalkd.environment.CHALKD_CONSOLE or null;
          actions = c.systemd.services.chalkd.environment.CHALKD_CONSOLE_ACTIONS or null;
          unit = c.systemd.services.chalkos-console.serviceConfig.TTYPath or null;
          consoleActions = c.systemd.services.chalkos-console.environment.CHALKOS_CONSOLE_ACTIONS or null;
          getty = c.systemd.services."getty@tty1".enable or true;
          autovt = c.systemd.services."autovt@tty1".enable or true;
          printk = c.boot.kernel.sysctl."kernel.printk" or null;
        };
      in
      {
        default = env w;
        installer = env (installer [ ]);
        noActions = env (worker [ { chalkos.console.actions.enable = false; } ]);
        off = env (worker [ { chalkos.console.enable = false; } ]);
      };
    expected = {
      default = {
        console = "1";
        actions = "1";
        unit = "/dev/tty1";
        consoleActions = "1";
        getty = false;
        autovt = false;
        printk = "1 4 1 7";
      };
      installer = {
        console = "1";
        actions = "1";
        unit = "/dev/tty1";
        consoleActions = "1";
        getty = false;
        autovt = false;
        printk = "1 4 1 7";
      };
      noActions = {
        console = "1";
        actions = "0";
        unit = "/dev/tty1";
        consoleActions = "0";
        getty = false;
        autovt = false;
        printk = "1 4 1 7";
      };
      off = {
        console = null;
        actions = null;
        unit = null;
        consoleActions = null;
        getty = true;
        autovt = true;
        printk = 4;
      };
    };
  };
  # No serial port or hypervisor console gets a getty. systemd's getty generator, which would start
  # them from the kernel's console= entries, is masked, and no image adds an instance itself.
  # nixpkgs's template unit stays, without a condition from chalkos.
  testNoSerialGetty = {
    expr =
      let
        c = w;
      in
      {
        generator = c.systemd.generators.systemd-getty-generator;
        condition = c.systemd.services."serial-getty@".serviceConfig ? ExecCondition;
        units = lib.filter (lib.hasPrefix "serial-getty@") (lib.attrNames c.systemd.units);
      };
    expected = {
      generator = "/dev/null";
      condition = false;
      units = [ "serial-getty@.service" ];
    };
  };
  # The nftables unit runs touch, cp, rm and nft in place of nixpkgs's three bash scripts. It keeps
  # nixpkgs's ruleset file. The unit saves the deletions that this ruleset includes.
  testNftablesUnitWithoutScripts = {
    expr =
      let
        s = w.systemd.services.nftables.serviceConfig;
        commands = map toString (s.ExecStart ++ [ s.ExecStartPost ] ++ s.ExecReload ++ s.ExecStop);
        # The names of the programs that the commands run, without the hash of a store path.
        programs = lib.unique (
          map (
            c: lib.last (builtins.match "([a-z0-9]{32}-)?(.*)" (baseNameOf (lib.head (lib.splitString " " c))))
          ) commands
        );
      in
      {
        inherit programs;
        rules = lib.hasSuffix "-nftables-rules" (toString (lib.elemAt s.ExecStart 1));
      };
    expected = {
      programs = [
        "touch"
        "nftables-rules"
        "cp"
        "nft"
        "rm"
      ];
      rules = true;
    };
  };
  # An image's own overlay can override chalkos's packages with overrideScope, because mkImage adds
  # the chalkos scope before the image's overlays. The overridden chalkd then replaces the scope's
  # on the system path.
  testImageOverlayOverridesTheChalkosScope = {
    expr =
      let
        onPath = name: c: lib.any (p: lib.getName p == name) c.environment.systemPackages;
        custom =
          (mkImage {
            name = "custom-metal";
            platform = "metal";
            modules = [
              {
                nixpkgs.overlays = [
                  (_: prev: {
                    chalkos = prev.chalkos.overrideScope (
                      _: sp: { chalkd = sp.chalkd.overrideAttrs { pname = "chalkd-custom"; }; }
                    );
                  })
                ];
              }
            ];
          }).nixos.config;
      in
      {
        scope = lib.elem workerImages.worker-metal.nixos.pkgs.chalkos.chalkd w.environment.systemPackages;
        custom = onPath "chalkd-custom" custom;
      };
    expected = {
      scope = true;
      custom = true;
    };
  };
  # Every image loads its IPE policy. This needs:
  #
  # - ipe in the single lsm= parameter that the kernel reads,
  # - audit, for the records that chalkd reads,
  # - the policy's text, in which the build fills in the store's root hash,
  # - the initrd unit that loads the policy before switch-root.
  #
  # The UKI's config sets no initrd, because the UKI build passes the policy's archive first and the
  # image's initrd after it.
  testModulePolicy =
    let
      version = import ../../version.nix;
      unit = w.boot.initrd.systemd.services.chalkos-module-policy;
    in
    {
      expr = {
        lsm = lib.filter (lib.hasPrefix "lsm=") w.boot.kernelParams;
        audit = lib.elem "audit=1" w.boot.kernelParams;
        policy = w.system.build.chalkosModulePolicy;
        ukiInitrd = w.boot.uki.settings.UKI.Initrd or null;
        unit = {
          inherit (unit) wantedBy before;
          inherit (unit.unitConfig) DefaultDependencies;
          inherit (unit.serviceConfig) Type RemainAfterExit;
          load = lib.hasSuffix "/bin/chalkos-module-policy load" unit.serviceConfig.ExecStart;
        };
        stored = lib.any (
          p: lib.hasInfix "chalkos-module-policy" (toString (p.source or p))
        ) w.boot.initrd.systemd.storePaths;
      };
      expected = {
        lsm = [ "lsm=ipe,landlock,yama,bpf" ];
        audit = true;
        policy = ''
          policy_name=chalkos policy_version=${version}
          DEFAULT action=ALLOW
          DEFAULT op=KMODULE action=DENY
          op=KMODULE boot_verified=TRUE action=ALLOW
          op=KMODULE dmverity_roothash=sha256:@ROOT_HASH@ action=ALLOW
        '';
        ukiInitrd = null;
        unit = {
          wantedBy = [ "sysinit.target" ];
          before = [ "sysinit.target" ];
          DefaultDependencies = false;
          Type = "oneshot";
          RemainAfterExit = true;
          load = true;
        };
        stored = true;
      };
    };
  # An image can turn off the module policy. It then has no ipe, no unit and nixpkgs's own UKI.
  testModulePolicyOptional =
    let
      c = worker [ { chalkos.kernel.modulePolicy.enable = false; } ];
    in
    {
      expr = {
        lsm = lib.any (lib.hasInfix "ipe") c.boot.kernelParams;
        unit = c.boot.initrd.systemd.services ? chalkos-module-policy;
        ukiInitrd = c.boot.uki.settings.UKI.Initrd != null;
      };
      expected = {
        lsm = false;
        unit = false;
        ukiInitrd = true;
      };
    };
  # The installer loads the policy too.
  testModulePolicyInstaller = {
    expr = (installer [ ]).boot.initrd.systemd.services ? chalkos-module-policy;
    expected = true;
  };
  # chalkos.usr.links adds host tools to /usr/bin and /usr/sbin. On a node, /usr is the store's file
  # system, so the links are in the store partition. The system also references them, so the store
  # partition contains the tools and the shell checks cover them. An image without links has none.
  testUsrLinks =
    let
      store = c: c.image.repart.partitions.${c.image.repart.verityStore.partitionIds.store};
      c = worker [
        (
          { pkgs, ... }:
          {
            chalkos.usr.links."bin/fstrim" = "${pkgs.util-linux}/bin/fstrim";
          }
        )
      ];
      inherit (store c) contents;
    in
    {
      expr = {
        tops = lib.attrNames contents;
        source = lib.hasInfix "chalkos-usr-links" contents."/bin".source;
        stored = lib.any (p: lib.hasInfix "chalkos-usr-links" (toString p)) c.system.extraDependencies;
        none = (store w).contents;
        usrIsStore = w.fileSystems."/nix/store".device;
      };
      expected = {
        tops = [ "/bin" ];
        source = true;
        stored = true;
        none = { };
        usrIsStore = "/usr/nix/store";
      };
    };
  # The kernel's modprobe helper loads the modules that pods need on demand. nixos-init sets it to
  # kmod's modprobe, an ELF program. No install or remove command in modprobe.d makes it run a
  # shell.
  testModprobeWithoutShell =
    let
      binary = w.boot.bootspec.extensions."org.nixos.nixos-init.v1".modprobe_binary;
    in
    {
      expr = {
        modprobe = lib.hasSuffix "/bin/modprobe" binary;
        kmod = lib.hasInfix "-kmod-" binary;
        commands = builtins.match "(.*\n)?[[:space:]]*(install|remove)[[:space:]].*" w.boot.extraModprobeConfig;
      };
      expected = {
        modprobe = true;
        kmod = true;
        commands = null;
      };
    };
}
