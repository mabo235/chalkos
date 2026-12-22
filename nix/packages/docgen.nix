# docgen writes the documentation pages that are generated from the code.
{ buildGoProgram }:
buildGoProgram {
  pname = "docgen";
  paths = [
    ../../cmd
    ../../pkg
  ];
}
