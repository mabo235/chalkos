# CEL expressions that rules and effects share. In a rule, config and oldConfig map apiVersion, kind
# and name to a document, and node is the node.
#
# chalkosLib.cel adds a __functor to these helpers, so that cel "expr" marks an expression of an
# orchestration descriptor. endpointURL returns such a marked expression.
let
  api = import ./kinds/api.nix;
in
rec {
  # The documents of a kind in the config c by name, or an empty map.
  documents =
    c: apiVersion: kind:
    ''(("${apiVersion}" in ${c} && "${kind}" in ${c}["${apiVersion}"]) ? ${c}["${apiVersion}"].${kind} : {})'';
  # The specs of the documents of a kind in c, ordered by name. Names are left out, so renaming the
  # only document of a kind does not count as a change.
  specs =
    c: apiVersion: kind:
    "cel.bind(d, ${documents c apiVersion kind}, d.map(n, d[n].spec))";
  # Whether the specs of a kind differ between oldConfig and config.
  specsChanged =
    apiVersion: kind: "${specs "config" apiVersion kind} != ${specs "oldConfig" apiVersion kind}";
  # The URL of an endpointRef. ref is a CEL expression for the reference, such as
  # "config.documents.Cluster.spec.endpoint". The result is an expression for a descriptor, like
  # that of chalkosLib.cel "…", and reads the port of the referenced Endpoint from endpoints.
  endpointURL = ref: {
    __cel = "endpoints[(${ref}).endpointRef.name].urls[(${ref}).endpointRef.port]";
  };
  # x as a list. A section or a value in networkd's documents is either a single one or a list.
  oneOrMany = x: "(type(${x}) == list ? ${x} : [${x}])";
  # The names and globs of Name= in the [Match] sections of the Network documents of the config c,
  # as strings that start and end with a space. systemd splits a value at spaces and tabs. Splitting
  # it here into a list of names would cost another loop in CEL.
  matchNames =
    c:
    let
      networks = documents c api.apiVersions.networkd "Network";
    in
    ''cel.bind(nets, ${networks}, cel.bind(matches, dyn(nets.map(n, "match" in nets[n].spec ? ${oneOrMany "nets[n].spec.match"} : []).flatten()), " " + dyn(matches.map(m, "name" in m ? ${oneOrMany "m.name"} : []).flatten()).join(" ").replace("\t", " ") + " "))'';
}
