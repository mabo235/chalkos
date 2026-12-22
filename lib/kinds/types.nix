# The option types for kind fields that the schema converter and the get paths recognise by name,
# and the pattern of a document's name.
{ lib }:
rec {
  # The name of the types that ref returns. The schema converter recognises them by it.
  refName = "chalkosRef";

  # A reference to a document of another kind. The argument is { kind; reserved ? [ ]; } or just the
  # kind. The value is the document's metadata.name. The kinds module fills in the target kind's
  # apiVersion. Reserved names stand for something that is not a document, such as the VRF default,
  # so documents of the target kind may not use them.
  ref =
    target:
    let
      t = if lib.isString target then { kind = target; } else target;
      unknown = lib.attrNames (
        removeAttrs t [
          "kind"
          "reserved"
        ]
      );
      reserved = t.reserved or [ ];
      badNames = lib.filter (n: !lib.isString n || builtins.match documentName n == null) reserved;
    in
    if !(t ? kind) || !lib.isString t.kind then
      throw ''chalkosLib.types.ref: give the kind of the documents the field names, as ref "VRF" or ref { kind = "VRF"; }''
    else if unknown != [ ] then
      throw "chalkosLib.types.ref ${t.kind}: ${lib.head unknown} is none of kind and reserved"
    else if badNames != [ ] then
      throw "chalkosLib.types.ref ${t.kind}: the reserved name ${builtins.toJSON (lib.head badNames)} is no document name, which matches ^${documentName}$"
    else
      lib.types.strMatching documentName
      // {
        name = refName;
        description = "name of a ${t.kind} document";
        chalkosRef = {
          inherit (t) kind;
          reserved = lib.unique reserved;
        };
      };

  # A reference to a key of a Secret document. chalkd gives its value to a granted unit as a
  # credential.
  secretRef =
    lib.types.submodule {
      options.secretRef = {
        name = lib.mkOption {
          type = lib.types.nonEmptyStr;
          description = "Name of the Secret document.";
        };
        key = lib.mkOption {
          type = lib.types.nonEmptyStr;
          description = "Key in the Secret's data.";
        };
      };
    }
    // {
      name = "chalkosSecretRef";
      description = "reference to a key of a Secret";
    };

  # A reference to an Endpoint document and, optionally, one of its ports by name. Kinds must call
  # the field endpointRef, so that a document reads endpoint: {endpointRef: {name: api, port:
  # apiserver}}. The image's checker resolves it like a secretRef.
  endpointRef =
    let
      # The module system replaces a submodule declared inside another one, which would turn this
      # type into a plain submodule. Keep the name in the replacement.
      named =
        t:
        t
        // {
          name = "chalkosEndpointRef";
          description = "reference to an Endpoint and one of its ports";
          substSubModules = m: named (t.substSubModules m);
        };
    in
    named (
      lib.types.submodule {
        options = {
          name = lib.mkOption {
            type = lib.types.nonEmptyStr;
            description = "Name of the Endpoint document.";
          };
          port = lib.mkOption {
            type = lib.types.nullOr lib.types.nonEmptyStr;
            default = null;
            description = "Name of one of its ports.";
          };
        };
      }
    );

  # An object with its own apiVersion, kind and metadata inside a spec, such as a Kubernetes
  # manifest that a flavor's service applies unchanged. It may be a Secret, so a kind with such a
  # field must be withheld.
  embeddedObject = lib.types.attrsOf lib.types.anything // {
    name = "chalkosEmbeddedObject";
    description = "embedded object with apiVersion, kind and metadata";
  };

  # An IPv4 or IPv6 address, which rules read with ip(), and an address range, which they read with
  # cidr().
  #
  # The schema converter gives them the formats ip and cidr. chalkctl and chalkd check these with
  # the parsers of ip() and cidr(), and also refuse what those accept but the outputs may not, such
  # as an address's zone. A value that passes the schema therefore parses in every rule and output.
  # The patterns here only apply to values that Nix checks, such as defaults and examples.
  address = lib.types.strMatching "[0-9A-Fa-f:.]+" // {
    name = "chalkosAddress";
    description = "IPv4 or IPv6 address";
  };
  prefix = lib.types.strMatching "[0-9A-Fa-f:.]+/[0-9]{1,3}" // {
    name = "chalkosPrefix";
    description = "address range";
  };

  # A container image reference with its registry and a tag, a digest or both, as
  # repository:tag@sha256:<digest>. The second type requires a version tag, v<major>.<minor>.<patch>
  # with an optional suffix.
  #
  # The schema converter gives them the formats image-reference and versioned-image-reference, which
  # chalkctl and chalkd check. The patterns here only apply to values that Nix checks, such as
  # defaults and examples.
  imageReference = lib.types.strMatching "[^ ]+[:@][^ ]+" // {
    name = "chalkosImageReference";
    description = "image reference";
  };
  versionedImageReference = lib.types.strMatching "[^ ]+:v[0-9]+\\.[0-9]+\\.[0-9]+[^ ]*" // {
    name = "chalkosVersionedImageReference";
    description = "image reference with a version tag";
  };

  # A port, or a range of ports written "<first>-<last>". The schema converter gives the range the
  # format port-range. chalkctl and chalkd check that both ports are from 1 to 65535 and that the
  # first is not higher than the last.
  portRange =
    lib.types.either (lib.types.ints.between 1 65535) (
      lib.types.strMatching "[1-9][0-9]{0,4}-[1-9][0-9]{0,4}"
    )
    // {
      name = "chalkosPortRange";
      description = "port or range of ports";
    };

  # A BGP neighbour's AS: an AS number, or external or internal to take it from the session.
  peerAS =
    lib.types.either (lib.types.enum [
      "external"
      "internal"
    ]) (lib.types.ints.between 1 4294967295)
    // {
      name = "chalkosPeerAS";
      description = "external, internal or an AS number";
    };

  # A document's metadata.name, as chalkcfg reads it.
  inherit (import ./api.nix) documentName;
}
