# chalkosLib, the module argument of every image's NixOS modules. The flake's lib also has it, next
# to mkImage and mkImages. It has the types for the fields of extension kinds, the renderers of
# chalkos.outputs, the validators of chalkos.validators and common effects.
#
# lib does not depend on pkgs, so chalkosLib has no store paths. A renderer is a value that
# chalkos.outputs.<name>.render turns into a command. A validator works the same way with
# chalkos.validators.<name>.program.
{ lib }:
let
  kindTypes = import ./kinds/types.nix { inherit lib; };
  api = import ./kinds/api.nix;
  # All kinds an image declares: those of its chalkos.kinds, passed as kinds, and networkd's.
  declaredKinds = kinds: lib.attrNames kinds ++ api.networkdKinds;
  refuseLib = import ./refuse.nix { inherit lib; };
  kindCheck = import ./kinds/check.nix {
    inherit lib declaredKinds;
    inherit (refuseLib) refuse;
  };
  # An effect that acts on units when one of outputs, or a document of one of kinds, changed.
  effectOn =
    action:
    {
      outputs ? [ ],
      kinds ? [ ],
    }:
    units: {
      inherit outputs kinds;
      ${action} = units;
    };
  # Only files in the Nix store can run as programs in the unit's mount namespace.
  noExec = {
    NoExecPaths = [ "/" ];
    ExecPaths = [ "/nix/store" ];
  };
  # The sandbox of a service without capabilities. It allows only Unix sockets, only programs from
  # the Nix store and only the system calls of a system service. The system is read-only, and
  # devices, /home and the shared /tmp are hidden. A unit widens CapabilityBoundingSet and
  # RestrictAddressFamilies as needed and lists the paths it writes in ReadWritePaths.
  hardened = noExec // {
    CapabilityBoundingSet = [ "" ];
    RestrictAddressFamilies = [ "AF_UNIX" ];
    NoNewPrivileges = true;
    ProtectSystem = "strict";
    ProtectHome = true;
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectKernelLogs = true;
    ProtectControlGroups = true;
    ProtectClock = true;
    ProtectHostname = true;
    RestrictNamespaces = true;
    RestrictRealtime = true;
    RestrictSUIDSGID = true;
    LockPersonality = true;
    MemoryDenyWriteExecute = true;
    SystemCallArchitectures = "native";
    SystemCallFilter = [ "@system-service" ];
  };
  # The sandbox of a unit that runs as root but needs no capabilities and no network. It allows only
  # programs from the Nix store and only the system calls of a system service.
  #
  # Unix sockets stay reachable, although the system is read-only and the network namespace private,
  # because a network namespace only hides abstract sockets. As root, the unit can therefore still
  # ask systemd over its socket to start any unit.
  rootNoCaps = noExec // {
    CapabilityBoundingSet = "";
    NoNewPrivileges = true;
    PrivateNetwork = true;
    RestrictAddressFamilies = [ "AF_UNIX" ];
    ProtectSystem = "strict";
    ProtectHome = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectControlGroups = true;
    SystemCallFilter = [ "@system-service" ];
    MemoryDenyWriteExecute = true;
    LockPersonality = true;
    RestrictRealtime = true;
    SystemCallArchitectures = "native";
  };
  # The type of a command option. Its value is one of:
  #
  # - a list of the program and its arguments, each a string or a package,
  # - a string, split at white space,
  # - a package, whose path is the program.
  #
  # argv turns the value into the list that chalkd runs. Arguments given as a list are not split.
  commandType =
    lib.types.either (lib.types.coercedTo lib.types.package toString lib.types.nonEmptyStr) (
      lib.types.nonEmptyListOf (lib.types.coercedTo lib.types.package toString lib.types.str)
    )
    // {
      description = "list of a program and its arguments, command or package";
    };
  # A duration in the format of Go's time.ParseDuration, such as 10s, 2m or 1h.
  duration = lib.types.strMatching "[0-9]+(ms|s|m|h)" // {
    name = "duration";
    description = "duration such as 10s, 2m or 1h";
  };
  # The JSON Schema of an operation's arguments, which chalkctl turns into flags. options has the
  # arguments by name.
  argsSchema =
    args:
    let
      typeOf =
        name: t:
        if t.name == "str" then
          { type = "string"; }
        else if t.name == "bool" then
          { type = "boolean"; }
        else if t.name == "int" then
          { type = "integer"; }
        else if t.name == "duration" then
          {
            type = "string";
            format = "duration";
          }
        else if t.name == "listOf" && t.nestedTypes.elemType.name == "str" then
          {
            type = "array";
            items.type = "string";
          }
        else
          throw "chalkosLib.operation: argument ${name} is ${t.description}; operations take bool, int, str, a list of str or a duration";
      property =
        name: o:
        typeOf name o.type
        // lib.optionalAttrs (o ? default) { inherit (o) default; }
        // lib.optionalAttrs (o ? description && o.description != null) { inherit (o) description; };
    in
    {
      type = "object";
      properties = lib.mapAttrs property args;
    };
  # The program and arguments of a value of commandType. builtins.split drops the string context,
  # that is the references to store paths, so each word gets the context of the whole string.
  argv =
    command:
    if lib.isList command then
      command
    else
      map (lib.addContextFrom command) (
        lib.filter (w: lib.isString w && w != "") (builtins.split "[[:space:]]+" command)
      );
in
{
  types = {
    inherit duration;
    inherit (kindTypes)
      ref
      secretRef
      endpointRef
      address
      prefix
      portRange
      imageReference
      embeddedObject
      ;
  };

  # lib.mkOption for a field of a kind, with these additional arguments:
  #
  # - rules: the field's change rules, each { rule; message or messageExpression; takes ? "refuse";
  #   description ? null; }, like the rules of a kind.
  # - unique: the values that must not repeat. Either true, or one or a list of
  #   { across ? "kind" or "list"; by ? [ field or { field; as ? null; } ]; as ? null; hint ? null; }.
  # - maxItems: the most items a list may have. It limits the cost of a rule that loops over the list.
  # - fixed: "node", "cluster" or a list of both. "node" generates a rule that keeps the field's value
  #   once the node has the state of the field's kind. "cluster" marks a field that must be the same on
  #   every node of a cluster, which chalkctl checks.
  #
  # The schema converter checks unique, maxItems and fixed against the field's type and place.
  mkOption =
    {
      rules ? [ ],
      unique ? false,
      maxItems ? null,
      fixed ? null,
      ...
    }@args:
    lib.mkOption (
      removeAttrs args [
        "rules"
        "unique"
        "maxItems"
        "fixed"
      ]
    )
    // lib.optionalAttrs (rules != [ ]) { "x-chalkos-rules" = rules; }
    // lib.optionalAttrs (unique != false) { "x-chalkos-unique" = unique; }
    // lib.optionalAttrs (maxItems != null) { "x-chalkos-maxItems" = maxItems; }
    // lib.optionalAttrs (fixed != null) { "x-chalkos-fixed" = fixed; };

  render = {
    # A Go text/template. The output file has the template's name without .tmpl. A missing or null
    # key prints as nothing.
    template = path: { template = path; };
    # A jq program. The output file has the program's name without .jq. Strings are written raw.
    jq = path: { jq = path; };
    # The unchanged documents of kinds, each as <Kind>/<name>.json.
    documents = kinds: { documents = kinds; };
  };

  check = {
    # A command that runs once. $OUT in its arguments is replaced by the output's directory.
    run = argv: { run = argv; };
    # A command that runs once for every file of the output that matches glob. In its arguments,
    # $FILE is replaced by the file's path and $OUT by the output's directory.
    each = glob: argv: {
      each = glob;
      run = argv;
    };
  };

  validate = {
    # A jq program that reads the documents by kind and prints the report of refusals.
    jq = path: { jq = path; };
  };

  restartOn = effectOn "restart";
  reloadOn = effectOn "reload";

  # Sandboxes for units. noExec only lets programs from the Nix store run. hardened is the sandbox
  # of a service without capabilities, which a unit widens as needed. rootNoCaps is for a unit that
  # runs as root but needs no capabilities and no network.
  sandbox = {
    inherit noExec hardened rootNoCaps;
  };

  # CEL expressions that rules and effects share; see cel.nix. Called with a string, it marks the
  # string as an expression of a descriptor: cel "target.name" is evaluated, while a plain Nix value
  # is used as it is.
  cel = import ./cel.nix // {
    __functor = _: expr: { __cel = expr; };
  };

  # A hook of chalkos.hooks: a program built with pkg/hook. Its options are the role a caller needs,
  # the program's sandbox, which extends chalkd's minimum for hook units, and the materials the
  # program gets as credentials.
  hook =
    {
      program,
      role ? "operator",
      sandbox ? hardened,
      materials ? [ ],
    }:
    {
      inherit
        program
        role
        sandbox
        materials
        ;
    };

  # Where a step of chalkos.orchestration runs: on the node it is about, on one node that the engine
  # picks from those expr selects and then keeps, or on every node expr selects.
  #
  # In an operation, expr selects nodes by their declared roles. An operation's step can also run in
  # chalkctl as an engine primitive. engine.issue issues a leaf certificate from a managed x509-ca
  # material of the cluster. engine.render renders a Go text/template, whose file is read into the
  # descriptor.
  on = {
    target = "target";
    anyOf = expr: { anyOf = expr; };
    each = expr: { each = expr; };
    engine = {
      issue =
        {
          name,
          from,
          subject,
          validity,
          usages ? [ "client" ],
          output ? null,
        }:
        {
          inherit name;
          engine = "issue";
          issue = {
            inherit
              from
              usages
              subject
              validity
              ;
          };
        }
        // lib.optionalAttrs (output != null) { inherit output; };
      render =
        {
          template,
          values ? { },
          name ? "render",
          output ? null,
        }:
        {
          inherit name;
          engine = "render";
          render = {
            template = if lib.isPath template then builtins.readFile template else template;
            inherit values;
          };
        }
        // lib.optionalAttrs (output != null) { inherit output; };
    };
  };

  # An operation of chalkos.orchestration.operations: a command of the flavor, run as chalkctl
  # <flavor> <name>.
  #
  # - args: options declared with lib.mkOption, which become the operation's flags. Their types are
  #   bool, int, str, a list of str or chalkosLib.types.duration. An argument maxMoves is the flag
  #   --max-moves, and args.maxMoves in CEL.
  # - steps: calls of hooks (hooks.<name>.on (on.anyOf …) { … }) or of the engine (on.engine.issue,
  #   on.engine.render), in order.
  # - cli: marks an operation that only chalkctl runs.
  # - derivesFrom: the managed materials the outputs are made from. Rotating one makes the outputs
  #   stale. If null, these are the materials its issue steps issue from. The image's build check
  #   refuses a list without a material that the steps read.
  operation =
    {
      help,
      args ? { },
      steps,
      cli ? false,
      derivesFrom ? null,
    }:
    {
      inherit help steps cli;
      args = argsSchema args;
      derivesFrom =
        if derivesFrom != null then
          derivesFrom
        else
          lib.unique (map (s: s.issue.from) (lib.filter (s: (s.engine or null) == "issue") steps));
    };

  # Tests for chalkos.tests from the YAML and JSON config files in the directory dir. Each file
  # becomes the config of a test named <prefix>-<file name without extension>. The test checks that
  # the image accepts the config, that every output renders and that the outputs' checks pass. Two
  # files with the same test name, such as a.yaml and a.json, are refused.
  exampleTests =
    prefix: dir:
    let
      # The name of the file's test, or null if the file is not a config file.
      testName =
        file:
        let
          m = builtins.match "(.*)\\.(yaml|yml|json)" file;
        in
        if m == null then null else "${prefix}-${lib.head m}";
      files = lib.attrNames (
        lib.filterAttrs (file: type: type == "regular" && testName file != null) (builtins.readDir dir)
      );
      byName = lib.groupBy testName files;
      clashes = lib.filterAttrs (_: fs: lib.length fs > 1) byName;
    in
    refuseLib.refuse (lib.mapAttrsToList (
      name: fs: "${toString dir}: ${lib.concatStringsSep " and " fs} both give the test ${name}"
    ) clashes) (lib.mapAttrs (_: fs: { config = dir + "/${lib.head fs}"; }) byName);

  # A simulation test of chalkos.tests: chalksim runs the scenarios in args.scenarios against the
  # image's bundle. args are the options of chalkos.tests.<name>.simulation.
  simulation = args: { simulation = args; };

  # Shared by chalkos's own modules. Extensions must not use it.
  internal =
    refuseLib
    // kindCheck
    // rec {
      inherit
        api
        kindTypes
        declaredKinds
        ;
      schema = import ./kinds/schema.nix { inherit lib; };
      get = import ./kinds/get.nix { inherit lib; };
      # Fields that make a kind a built-in one of the group.
      builtin = group: {
        inherit group;
        inherit (api) version;
        builtin = true;
      };
      inherit commandType argv;
      # The type of a program option: a value of commandType, or an attribute set from a builder
      # such as chalkosLib.render. The option's module checks the attribute set.
      programType =
        builders:
        lib.types.either commandType (lib.types.attrsOf lib.types.raw)
        // {
          description = "list of a program and its arguments, command, package or ${builders} value";
        };
      # A DNS name: letters, digits, dots and dashes, with a letter or digit at the start and end.
      dnsName = "[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?";
    };
}
