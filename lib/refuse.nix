# Error reporting of chalkos's modules. Each check returns a list of problems, as messages that name
# the option. refuse throws all of them at once, so that one evaluation reports every problem. The
# phrases that messages share are here too.
{ lib }:
{
  # Returns value, or throws all problems, one per line.
  refuse =
    problems: value: if problems == [ ] then value else throw (lib.concatStringsSep "\n" problems);

  # The pattern of names that are used for files and directories on the node and in commands, such
  # as those of outputs and validators: lower-case letters, digits and dashes, with a letter or
  # digit at the start and end.
  inherit (import ./kinds/api.nix) plainName;

  # Describes an attribute set, given where another value was expected, by the names of its
  # attributes.
  attrsetText =
    set:
    if set == { } then
      "an empty attribute set"
    else
      "an attribute set of ${lib.concatStringsSep ", " (lib.attrNames set)}";

  # How a message refers to an image: by its name, or as "the image" if it has none.
  imageText = name: if name == null then "the image" else "the image ${name}";
}
