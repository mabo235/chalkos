# Converts kind declarations into JSON Schema, draft 2020-12, the schema dialect of OpenAPI 3.1.
# Each option type maps to one schema. A type without a mapping fails the evaluation and names the
# option, so a schema never accepts more or less than the options declare.
{ lib }:
let
  types = import ./types.nix { inherit lib; };
  api = import ./api.nix;

  # Whether a value can be written as JSON. Literal expressions, paths, packages and functions only
  # make sense to Nix.
  isPlain =
    v:
    if lib.isFunction v || lib.isPath v || lib.isDerivation v then
      false
    else if lib.isAttrs v then
      !(v ? _type) && lib.all isPlain (lib.attrValues v)
    else if lib.isList v then
      lib.all isPlain v
    else
      true;

  # The integer types of lib.types.ints by their type name.
  intRanges = {
    unsignedInt8 = {
      minimum = 0;
      maximum = 255;
    };
    unsignedInt16 = {
      minimum = 0;
      maximum = 65535;
    };
    unsignedInt32 = {
      minimum = 0;
      maximum = 4294967295;
    };
    signedInt8 = {
      minimum = -128;
      maximum = 127;
    };
    signedInt16 = {
      minimum = -32768;
      maximum = 32767;
    };
    signedInt32 = {
      minimum = -2147483648;
      maximum = 2147483647;
    };
    unsignedInt.minimum = 0;
    positiveInt.minimum = 1;
  };

  # ints.between has its bounds only in its description, so parse them from there.
  betweenRange =
    at: description:
    let
      m = builtins.match "integer between (-?[0-9]+) and (-?[0-9]+) \\(both inclusive\\)" description;
    in
    if m == null then
      throw "${at}: cannot read the bounds of ints.between from \"${description}\""
    else
      {
        minimum = builtins.fromJSON (builtins.elemAt m 0);
        maximum = builtins.fromJSON (builtins.elemAt m 1);
      };

  secretRefSchema = {
    type = "object";
    properties.secretRef = {
      type = "object";
      properties = {
        name = {
          type = "string";
          minLength = 1;
        };
        key = {
          type = "string";
          minLength = 1;
        };
      };
      required = [
        "key"
        "name"
      ];
      additionalProperties = false;
    };
    required = [ "secretRef" ];
    additionalProperties = false;
    # A reference to a key of a Secret. Every image has the core kind Secret, so its apiVersion is
    # known here.
    "x-chalkos-ref" = {
      apiVersion = api.apiVersions.core;
      kind = "Secret";
      key = true;
    };
  };

  # An endpointRef: the name of an Endpoint and, optionally, one of its ports. Every image has the
  # core kind Endpoint, so its apiVersion is known here.
  endpointRefSchema = {
    type = "object";
    properties = {
      name = {
        type = "string";
        minLength = 1;
      };
      # Optional. null is allowed because the option's default is null.
      port.anyOf = [
        {
          type = "string";
          minLength = 1;
        }
        { type = "null"; }
      ];
    };
    required = [ "name" ];
    additionalProperties = false;
    "x-chalkos-ref" = {
      apiVersion = api.apiVersions.core;
      kind = "Endpoint";
      port = true;
    };
  };

  # The schema of the type t at the option path `at`. ctx describes where the type is:
  #
  # - kind and state: the kind's name and state.
  # - inItem: inside a list's items or a map's values, where no field may be fixed.
  # - inNullable: below a nullable group, which a config may set to null.
  # - inOptional: below an option with a default. A config may leave that option out, and then only
  #   fields with their own defaults are filled in.
  typeSchema =
    ctx: at: t:
    let
      n = t.name;
    in
    if n == types.secretRef.name then
      secretRefSchema
    else if n == types.endpointRef.name then
      endpointRefSchema
    else if n == types.refName then
      {
        type = "string";
        pattern = "^(?:${types.documentName})$";
        # resolveRefs adds the target's apiVersion, because it depends on the image's kinds.
        "x-chalkos-ref" = {
          inherit (t.chalkosRef) kind;
        }
        // lib.optionalAttrs (t.chalkosRef.reserved != [ ]) { inherit (t.chalkosRef) reserved; };
      }
    else if n == types.embeddedObject.name then
      {
        type = "object";
        properties = {
          apiVersion = {
            type = "string";
            minLength = 1;
          };
          kind = {
            type = "string";
            minLength = 1;
          };
          metadata.type = "object";
        };
        required = [
          "apiVersion"
          "kind"
          "metadata"
        ];
        "x-chalkos-embedded-object" = true;
      }
    else if n == types.portRange.name then
      {
        anyOf = [
          {
            type = "integer";
            minimum = 1;
            maximum = 65535;
          }
          {
            type = "string";
            format = "port-range";
          }
        ];
      }
    else if n == types.address.name then
      {
        type = "string";
        format = "ip";
      }
    else if n == types.prefix.name then
      {
        type = "string";
        format = "cidr";
      }
    else if n == types.imageReference.name then
      {
        type = "string";
        format = "image-reference";
      }
    else if n == types.versionedImageReference.name then
      {
        type = "string";
        format = "versioned-image-reference";
      }
    else if n == types.peerAS.name then
      {
        anyOf = [
          {
            enum = [
              "external"
              "internal"
            ];
          }
          {
            type = "integer";
            minimum = 1;
            maximum = 4294967295;
          }
        ];
      }
    else if n == "str" then
      { type = "string"; }
    else if n == "nonEmptyStr" then
      {
        type = "string";
        minLength = 1;
      }
    else if lib.hasPrefix "strMatching " n then
      {
        type = "string";
        # builtins.match matches the whole string, but a JSON Schema pattern matches any part of it,
        # so add anchors. Nix patterns are POSIX ERE and JSON Schema patterns ECMA-262. Classes such
        # as [[:alpha:]] differ between the two, so patterns should only use their common subset.
        pattern = "^(?:${t.functor.payload.pattern})$";
      }
    else if n == "bool" then
      { type = "boolean"; }
    else if n == "int" then
      { type = "integer"; }
    else if intRanges ? ${n} then
      { type = "integer"; } // intRanges.${n}
    else if n == "intBetween" then
      { type = "integer"; } // betweenRange at t.description
    else if n == "float" then
      { type = "number"; }
    else if n == "enum" then
      { enum = t.functor.payload.values; }
    else if n == "nullOr" then
      {
        anyOf = [
          (typeSchema (ctx // { inNullable = true; }) at t.nestedTypes.elemType)
          { type = "null"; }
        ];
      }
    else if n == "listOf" then
      {
        type = "array";
        items = typeSchema (ctx // { inItem = true; }) "${at}.*" t.nestedTypes.elemType;
      }
      # nonEmptyListOf has the type name "listOf", because it only adds a check to listOf. Its
      # description is the only sign of it. Other types made with addCheck, such as nonEmptyStr,
      # also keep the name of their base type, but the schema of that base type already has their
      # constraint.
      // lib.optionalAttrs (lib.hasPrefix "non-empty " t.description) { minItems = 1; }
    else if n == "attrsOf" || n == "lazyAttrsOf" then
      {
        type = "object";
        additionalProperties = typeSchema (ctx // { inItem = true; }) "${at}.<name>" t.nestedTypes.elemType;
      }
    else if n == "submodule" then
      groupSchema ctx at (t.getSubOptions [ ])
    else
      throw ''
        ${at}: the option type ${t.description} has no JSON Schema mapping. Kinds accept str,
        nonEmptyStr, strMatching, bool, int, ints.*, port, float, enum, nullOr, listOf, attrsOf,
        submodule and the types of chalkosLib.types.
      '';

  # attrsOf and lazyAttrsOf read a submodule's options before any attribute name is known. A default
  # or example computed from the submodule's `name` argument then has the module system's
  # placeholder instead of a real value. It must not reach the schema.
  leaksNamePlaceholder = v: lib.hasInfix "‹name›" (builtins.toJSON v);

  # Why chalkd could not read the rule r, or null. `at` is its option path, such as
  # chalkos.kinds.Rack.spec.location.rules[0]. chalkos.kinds already checks the types of kind rules,
  # but a field's rules come unchecked from chalkosLib.mkOption. Checking them here reports a
  # misspelt attribute with its option path, instead of in the image's build log by chalkos-rules.
  ruleRefusal =
    at: r:
    let
      attributes = [
        "rule"
        "message"
        "messageExpression"
        "takes"
        "reason"
        "description"
      ];
      unknown = lib.subtractLists attributes (lib.attrNames r);
      takes = r.takes or null;
      reason = r.reason or null;
    in
    if !lib.isAttrs r then
      "${at} is no rule; give { rule = \"<CEL>\"; message = \"...\"; }"
    else if unknown != [ ] then
      "${at}: ${lib.concatStringsSep ", " unknown} ${
        if lib.length unknown == 1 then "is" else "are"
      } none of rule, message, messageExpression, takes, reason and description"
    else if !lib.isString (r.rule or null) || r.rule == "" then
      "${at} has no rule; set rule to the CEL expression that is true for every change the node accepts"
    else if
      takes != null
      && !lib.elem takes [
        "refuse"
        "reset"
        "reinstall"
      ]
    then
      "${at}.takes: ${builtins.toJSON takes} is none of refuse, reset and reinstall"
    else if reason != null && builtins.match api.reason reason == null then
      "${at}.reason: ${builtins.toJSON reason} is no reason: ${api.reasonForm}"
    # Reasons in chalkos.dev are reserved for the node itself. A rule that refused with
    # INSTALLED_AND_REBOOTS, for example, would look like an install the node accepted.
    else if reason != null && lib.hasPrefix "${api.groups.core}/" reason then
      "${at}.reason: ${builtins.toJSON reason} is in ${api.groups.core}, the domain of the node's own reasons: write NAME, in the API group of the rule's kind, or domain/NAME in a domain of your own"
    else
      null;

  # A rule as it appears in the schema: attributes that are null are left out, and takes has its
  # default. Go therefore reads the same shape for the rules of a field and of a kind.
  ruleSchema =
    at: r:
    let
      refusal = ruleRefusal at r;
    in
    if refusal != null then
      throw refusal
    else
      lib.filterAttrs (_: v: v != null) ({ takes = "refuse"; } // r);

  # Rules as they appear in the schema. `at` is their option path, such as chalkos.kinds.Rack.rules.
  rulesSchema = at: lib.imap0 (i: ruleSchema "${at}[${toString i}]");

  # The normalisers for comparing the values of a key. chalkd implements them: ip and cidr compare
  # like the rules' ip() and cidr(), host like registry hosts, and lower in lower case.
  inherit (api) normalisers;

  # The schema s without the null branch that nullOr adds.
  nonNull =
    s:
    let
      others = lib.filter (b: b != { type = "null"; }) (s.anyOf or [ ]);
    in
    if s ? anyOf && lib.length others == 1 then lib.head others else s;
  isSecretRef = s: (s."x-chalkos-ref".key or false) == true;
  isEndpointRef = s: (s."x-chalkos-ref".port or false) == true;
  isObject = s: (s.type or null) == "object" && s ? properties;
  # Whether a key can compare the value: it is not a list, an object or a secretRef.
  isScalar =
    s:
    let
      t = nonNull s;
    in
    !isSecretRef t
    && !(lib.elem (t.type or null) [
      "array"
      "object"
    ]);
  # The branches of the schema s, with nested anyOf flattened and null left out.
  valueBranches =
    s:
    lib.filter (b: b != { type = "null"; }) (
      if s ? anyOf then lib.concatMap valueBranches s.anyOf else [ s ]
    );
  isStringBranch = b: (b.type or null) == "string" || (b ? enum && lib.all lib.isString b.enum);
  # Whether at least some of the field's values are strings. Normalisers only read strings.
  takesStrings = s: lib.any isStringBranch (valueBranches s);
  takesOnlyStrings = s: lib.all isStringBranch (valueBranches s);

  # The uniqueness declarations of a field or of a kind's spec. `of` describes the value for
  # messages, s is its schema, and unique is the declaration at the option path `at`.
  #
  # In the result every declaration has its scope across, its by fields have the form { field; as;
  # }, and null attributes are left out, so that Go reads one shape. If chalkd could not check a
  # declaration, or would compare values the field never has, the result has a refusal instead. It
  # names the place of the declaration.
  uniqueDeclarations =
    at: of: s: unique:
    let
      t = nonNull s;
      isList = (t.type or null) == "array";
      item = if isList then nonNull t.items else t;
      what = if isList then "the items of ${of}" else of;
      are = if isList then "are" else "is";
      fail = msg: "${at}: ${msg}";
      member =
        f:
        let
          m = if lib.isString f then { field = f; } else f;
          extra = lib.attrNames (
            removeAttrs m [
              "field"
              "as"
            ]
          );
          field = item.properties.${m.field} or null;
          as = m.as or null;
        in
        if !lib.isAttrs m || !lib.isString (m.field or null) then
          fail "by takes field names or { field; as; }"
        else if extra != [ ] then
          fail "${lib.head extra} of by's ${m.field} is none of field and as"
        else if field == null then
          fail "by names ${m.field}, which is no field of ${what}, whose fields are ${lib.concatStringsSep ", " (lib.attrNames item.properties)}"
        else if !isScalar field then
          fail "by names ${m.field}, a list, an object or a secretRef, which a key cannot hold"
        else if as != null && !takesStrings field then
          fail "${m.field} holds no strings, which a normaliser reads"
        else if as != null && !takesOnlyStrings field then
          fail "${m.field} holds values other than strings too, which a normaliser cannot read"
        else if as != null && !lib.elem as normalisers then
          fail (unknownNormaliser as)
        else
          { inherit (m) field; } // lib.optionalAttrs (as != null) { inherit as; };
      unknownNormaliser =
        a: "the normaliser ${builtins.toJSON a} is none of ${lib.concatStringsSep ", " normalisers}";
      declaration =
        d:
        let
          extra = lib.attrNames (
            removeAttrs d [
              "across"
              "by"
              "as"
              "hint"
            ]
          );
          by = d.by or null;
          as = d.as or null;
          hint = d.hint or null;
          across = d.across or (if isList && by != null then "list" else "kind");
          members = if lib.isList by then map member by else [ ];
          refused = lib.findFirst lib.isString null members;
        in
        if !lib.isAttrs d then
          fail "a declaration is an attribute set { across; by; as; hint; }"
        else if extra != [ ] then
          fail "${lib.head extra} is none of across, by, as and hint"
        else if isSecretRef t || isSecretRef item then
          fail "a secretRef names a key of a Secret, which is no value to compare"
        else if isEndpointRef t || isEndpointRef item then
          fail "an endpointRef names an Endpoint, which is no value to compare"
        else if (t.type or null) == "object" && !isObject t then
          fail "${of} is a map, whose keys are unique already"
        else if isList && (item.type or null) == "array" then
          fail "${of} is a list of lists"
        else if
          !lib.elem across [
            "kind"
            "list"
          ]
        then
          fail "across is kind or list, not ${builtins.toJSON across}"
        else if across == "list" && !isList then
          fail "across = \"list\" compares the items of a list, and ${of} is none"
        else if by == null && !isScalar item then
          fail "${what} ${are} ${
            if isList then "objects" else "an object"
          }; give by, the fields that make up the key"
        else if by != null && !isObject item then
          fail "by names fields of objects, and ${what} ${are} none; leave by out to compare the values themselves"
        else if by != null && (!lib.isList by || by == [ ]) then
          fail "by is a list of one field or more"
        else if by != null && as != null then
          fail "as goes on each field of by"
        else if as != null && !takesStrings item then
          fail "a normaliser reads strings, and ${what} ${are} none"
        else if as != null && !takesOnlyStrings item then
          fail "a normaliser reads strings alone, and ${what} may hold other values too"
        else if hint != null && !lib.isString hint then
          fail "hint is a string"
        else if as != null && !lib.elem as normalisers then
          fail (unknownNormaliser as)
        else if refused != null then
          refused
        else
          {
            inherit across;
          }
          // lib.optionalAttrs (by != null) { by = members; }
          // lib.optionalAttrs (as != null) { inherit as; }
          // lib.optionalAttrs (hint != null) { inherit hint; };
    in
    if unique == true then
      [ (declaration { }) ]
    else if lib.isAttrs unique then
      [ (declaration unique) ]
    else if lib.isList unique then
      map declaration unique
    else
      [ "${at} is true, a declaration or a list of declarations" ];

  # The first refusal among the declarations, or null if chalkd can check all of them.
  uniqueRefusal =
    at: of: s: unique:
    lib.findFirst lib.isString null (uniqueDeclarations at of s unique);

  # The x-chalkos-unique of the declarations. Throws their first refusal.
  uniqueSchema =
    at: of: s: unique:
    let
      refusal = uniqueRefusal at of s unique;
    in
    if refusal != null then throw refusal else uniqueDeclarations at of s unique;

  # Why chalkd cannot keep the field's fixed value f, or null. chalkosLib.mkOption stores f under
  # x-chalkos-fixed; `at` is its option path.
  #
  # - f must be "node", "cluster" or a list of both.
  # - A field inside a list's items or a map's values has no value of its own to keep.
  # - "node" needs the kind's state, ctx.state.
  # - The rule of "node" only runs if the delivered config has the field. Every valid config must
  #   therefore have it once defaults are filled in. So it cannot be below a nullable group, and
  #   ctx.optional must not be set, which means that a config may leave the field out.
  fixedRefusal =
    ctx: at: f:
    let
      scopes = lib.toList f;
    in
    if ctx.inItem then
      "${at}: a field of a list's items or a map's values is compared as part of the list or map; mark the list or the map itself"
    else if
      scopes == [ ]
      || lib.any (
        s:
        !lib.elem s [
          "node"
          "cluster"
        ]
      ) scopes
    then
      "${at}: ${builtins.toJSON f} is none of \"node\", \"cluster\" and [ \"node\" \"cluster\" ]"
    else if lib.elem "node" scopes && ctx.state == null then
      "${at}: \"node\" keeps the field once the node holds its flavor's state, and chalkos.kinds.${ctx.kind}.state names none; set it to the fact that is null until then"
    else if lib.elem "node" scopes && ctx.inNullable then
      "${at}: \"node\" keeps the field once the node holds its flavor's state, and a group above the field is nullable: a config that sets the group to null drops the field's value without its rule seeing it; mark the field \"cluster\" alone, or make the group not nullable"
    else if lib.elem "node" scopes && ctx.optional then
      "${at}: \"node\" keeps the field once the node holds its flavor's state, and a config may leave the field out, as the schema neither gives it a default nor requires it: the node would drop the field's value without its rule seeing it; give the field a plain default, or make it required, with no default on it or on any option above it"
    else
      null;

  # The rule that fixed = "node" adds to the field at `at`, whose schema is s. It keeps the field's
  # value once the node has the state of the kind, ctx.state.
  #
  # The message has the field's path below the spec and ends with the state's remedy. For a string
  # or a list of strings it also has the old and new values. The static message is for other types,
  # and for when messageExpression fails on a null value.
  fixedNodeRule =
    ctx: at: s:
    let
      field = lib.removePrefix "chalkos.kinds.${ctx.kind}.spec." at;
      t = nonNull s;
      inherit (ctx) state;
      tail = "; it is fixed once ${state.description}, so keep it, or ${state.remedy}";
      shown =
        if isStringBranch t then
          {
            old = "oldSelf";
            new = "self";
          }
        else if (t.type or null) == "array" && isStringBranch (nonNull t.items) then
          {
            old = ''oldSelf.join(", ")'';
            new = ''self.join(", ")'';
          }
        else
          null;
    in
    {
      description = "The field ${field} stays once ${state.description}.";
      rule = "facts.${state.fact} == null || self == oldSelf";
      message = "the config changes ${field}${tail}";
    }
    // lib.optionalAttrs (shown != null) {
      messageExpression = ''"the config changes ${field} from " + ${shown.old} + " to " + ${shown.new} + "${tail}"'';
    };

  optionSchema =
    ctx: at: opt:
    let
      # Whether the schema has the default. It leaves out one that JSON cannot represent, such as a
      # function.
      schemaDefault = opt ? default && isPlain opt.default && !leaksNamePlaceholder opt.default;
      # If a config leaves out an option with a default, the fields below it are missing too, except
      # those filled in from their own defaults.
      below = ctx // {
        inOptional = ctx.inOptional || opt ? default;
      };
      s = typeSchema below at (opt.type or (throw "${at} declares no type"));
      fixed = opt."x-chalkos-fixed" or [ ];
      # A config may leave the field out if the schema has no default for it, but the module system
      # does and so does not require it. The same applies if an option above it has a default.
      optional = !schemaDefault && (opt ? default || ctx.inOptional);
      refusal = fixedRefusal (ctx // { inherit optional; }) "${at}.fixed" fixed;
      scopes =
        if !(opt ? "x-chalkos-fixed") then
          [ ]
        else if refusal != null then
          throw refusal
        else
          lib.toList fixed;
      # The field's change rules, which chalkosLib.mkOption stores under x-chalkos-rules, and the
      # rule of fixed = "node".
      rules =
        (opt."x-chalkos-rules" or [ ]) ++ lib.optional (lib.elem "node" scopes) (fixedNodeRule ctx at s);
    in
    s
    // lib.optionalAttrs (opt ? "x-chalkos-unique") {
      "x-chalkos-unique" = uniqueSchema "${at}.unique" at s opt."x-chalkos-unique";
    }
    # The most items a list may have, which chalkosLib.mkOption stores under x-chalkos-maxItems.
    // lib.optionalAttrs (opt ? "x-chalkos-maxItems") {
      maxItems =
        let
          n = opt."x-chalkos-maxItems";
        in
        if (s.type or null) != "array" then
          throw "${at}.maxItems: maxItems bounds a list, and ${opt.type.description} is none"
        else if !lib.isInt n || n < 1 then
          throw "${at}.maxItems: ${builtins.toJSON n} is no positive integer"
        else
          n;
    }
    // lib.optionalAttrs (lib.isString (opt.description or null)) { inherit (opt) description; }
    // lib.optionalAttrs schemaDefault {
      inherit (opt) default;
    }
    // lib.optionalAttrs (opt ? example && isPlain opt.example && !leaksNamePlaceholder opt.example) {
      examples = [ opt.example ];
    }
    // lib.optionalAttrs (rules != [ ]) {
      "x-chalkos-rules" = rulesSchema "${at}.rules" rules;
    }
    # The field must be the same on every node of a cluster.
    // lib.optionalAttrs (lib.elem "cluster" scopes) { "x-chalkos-fixed" = "cluster"; };

  # Why v, which is not an option declaration, is not a group of declarations either, or null. A
  # type such as lib.types.int is an attribute set too, and is easily written by mistake in place of
  # an option of that type.
  groupRefusal =
    at: v:
    if (v._type or null) == "option-type" then
      "${at} is a type; declare the field as lib.mkOption { type = ...; }"
    else if !lib.isAttrs v then
      "${at} is neither an option declaration nor a group of them"
    else
      null;

  # An option without a default is required. A group is required if one of its options is.
  isRequired =
    at: v:
    if lib.isOption v then
      !(v ? default)
    else if groupRefusal at v != null then
      throw (groupRefusal at v)
    else
      lib.any (name: isRequired "${at}.${name}" v.${name}) (lib.attrNames v);

  # A group of option declarations, nested as in a module's options, becomes an object that accepts
  # no other fields.
  groupSchema =
    ctx: at: tree:
    if groupRefusal at tree != null then
      throw (groupRefusal at tree)
    else
      let
        options = removeAttrs tree [ "_module" ];
        required = lib.filter (name: isRequired "${at}.${name}" options.${name}) (lib.attrNames options);
      in
      {
        type = "object";
        properties = lib.mapAttrs (
          name: v:
          if lib.isOption v then optionSchema ctx "${at}.${name}" v else groupSchema ctx "${at}.${name}" v
        ) options;
        additionalProperties = false;
      }
      // lib.optionalAttrs (required != [ ]) { inherit required; };
in
rec {
  inherit
    uniqueRefusal
    ruleRefusal
    groupRefusal
    fixedRefusal
    ;

  # The schema of a whole document of a kind, around the schema of its spec. x-chalkos-kind has the
  # rules over the kind's documents, if there are any. The schema's description is that of the kind.
  envelope =
    {
      kind,
      group,
      version,
      multiple,
      spec,
      rules ? [ ],
      description ? null,
      withheld ? false,
    }:
    {
      "$schema" = "https://json-schema.org/draft/2020-12/schema";
      title = kind;
      type = "object";
      properties = {
        apiVersion.const = "${group}/${version}";
        kind.const = kind;
        metadata = {
          type = "object";
          properties.name = {
            type = "string";
            pattern = "^${types.documentName}$";
          };
          required = [ "name" ];
          additionalProperties = false;
        };
        inherit spec;
      };
      required = [
        "apiVersion"
        "kind"
        "metadata"
        "spec"
      ];
      additionalProperties = false;
      "x-chalkos-kind" = {
        inherit
          group
          version
          kind
          multiple
          ;
      }
      // lib.optionalAttrs (rules != [ ]) { rules = rulesSchema "chalkos.kinds.${kind}.rules" rules; }
      // lib.optionalAttrs withheld { withheld = true; };
    }
    // lib.optionalAttrs (description != null) { inherit description; };

  # The schema of a kind whose spec is declared with options.
  #
  # - unique: tuples of spec fields that no two documents may share. They are stored on the spec, like
  #   a field's declarations on the field.
  # - specRules: rules for the spec of each document, also stored on the spec. The rules engine binds
  #   self to the spec of one document at a time.
  # - state: { fact; description; remedy; } or null. Once the node has this state, fields with
  #   fixed = "node" keep their value. The messages of their rules end with the remedy.
  kindSchema =
    {
      kind,
      group,
      version,
      multiple,
      spec,
      rules ? [ ],
      specRules ? [ ],
      unique ? [ ],
      description ? null,
      withheld ? false,
      state ? null,
    }:
    let
      at = "chalkos.kinds.${kind}";
      specSchema = groupSchema {
        inherit kind state;
        inItem = false;
        inNullable = false;
        inOptional = false;
      } "${at}.spec" spec;
    in
    # An embedded object may be a Secret, and the config that units read is world-readable. The
    # documents of a withheld kind only reach the units granted it, as credentials.
    if !withheld && embedsObjects specSchema then
      throw "${at}: its spec embeds objects, which may hold Secrets, so the kind sets withheld = true"
    else
      envelope {
        inherit
          kind
          group
          version
          multiple
          rules
          description
          withheld
          ;
        spec =
          specSchema
          // lib.optionalAttrs (unique != [ ]) {
            "x-chalkos-unique" = uniqueSchema "${at}.unique" "${at}.spec" specSchema unique;
          }
          // lib.optionalAttrs (specRules != [ ]) {
            "x-chalkos-rules" = rulesSchema "${at}.specRules" specRules;
          };
      };

  fileName =
    {
      kind,
      group,
      version,
      ...
    }:
    "${group}_${version}_${kind}.json";

  # Whether a schema, as a JSON value, has an embedded object anywhere below it.
  embedsObjects =
    v:
    if lib.isAttrs v then
      v ? "x-chalkos-embedded-object" || lib.any embedsObjects (lib.attrValues v)
    else if lib.isList v then
      lib.any embedsObjects v
    else
      false;

  # Every x-chalkos-ref in a schema, a JSON value, in no particular order.
  refsOf =
    v:
    if lib.isAttrs v then
      lib.optional (v ? "x-chalkos-ref") v."x-chalkos-ref"
      ++ lib.concatMap refsOf (lib.attrValues (removeAttrs v [ "x-chalkos-ref" ]))
    else if lib.isList v then
      lib.concatMap refsOf v
    else
      [ ];

  # The schemas of chalkos.kinds by file name, as the image ships them. Each reference gets the
  # apiVersion of its target kind. The metadata.name of each kind refuses the names that references
  # to it reserve.
  #
  # A reference to a kind that chalkos.kinds does not have fails the evaluation and names the kind
  # that contains it. networkd's kinds cannot be targets, because their schemas come from systemd's
  # tables.
  resolveRefs =
    schemas:
    let
      byKind = lib.mapAttrs' (
        _: s: lib.nameValuePair s."x-chalkos-kind".kind s.properties.apiVersion.const
      ) schemas;
      fill =
        from: v:
        if lib.isAttrs v then
          lib.mapAttrs (n: x: if n == "x-chalkos-ref" then target from x else fill from x) v
        else if lib.isList v then
          map (fill from) v
        else
          v;
      target =
        from: r:
        if byKind ? ${r.kind} then
          r // { apiVersion = byKind.${r.kind}; }
        else
          throw "chalkos.kinds.${from}: a field references the kind ${r.kind}, which chalkos.kinds does not declare; it declares ${lib.concatStringsSep ", " (lib.sort lib.lessThan (lib.attrNames byKind))}";
      refs = lib.concatMap refsOf (lib.attrValues schemas);
      reservedOf =
        kind:
        lib.sort lib.lessThan (
          lib.unique (lib.concatMap (r: r.reserved or [ ]) (lib.filter (r: r.kind == kind) refs))
        );
      refuse =
        s:
        let
          names = reservedOf s."x-chalkos-kind".kind;
        in
        if names == [ ] then
          s
        else
          lib.recursiveUpdate s { properties.metadata.properties.name.not.enum = names; };
    in
    lib.mapAttrs (_: s: refuse (fill s."x-chalkos-kind".kind s)) schemas;
}
