# Checks the kinds that a grant, an output, a validator or an effect refers to against those the
# image declares: the attributes of chalkos.kinds, passed as kinds, and networkd's. A unit must not
# start without the documents it expects, so a misspelled kind fails the evaluation.
#
# - kindProblems lists undeclared kinds, Secret and withheld kinds, because no program reads
#   Secret or withheld documents. Each problem starts with `where`.
# - grantProblems is the same but allows withheld kinds, whose documents a granted unit gets as
#   credentials.
# - checkKinds returns value, or throws the grant's problems.
{
  lib,
  declaredKinds,
  refuse,
}:
let
  grantProblems =
    kinds: where: names:
    let
      declared = declaredKinds kinds;
    in
    map (
      k:
      "${where}: the image declares no kind ${k}; it declares ${lib.concatStringsSep ", " (lib.sort lib.lessThan declared)}"
    ) (lib.filter (k: !lib.elem k declared) names)
    ++ lib.optional (lib.elem "Secret" names) "${where}: a unit does not read Secret documents; it gets the values the secretRef fields of its kinds name";
  kindProblems =
    kinds: where: names:
    grantProblems kinds where names
    ++ map (
      k:
      "${where}: a program does not read ${k} documents; the kind is withheld, so they reach only the units granted the kind, as credentials"
    ) (lib.filter (k: kinds.${k}.withheld or false) names);
in
{
  inherit kindProblems;
  checkKinds =
    kinds: where: names: value:
    refuse (grantProblems kinds where names) value;
}
