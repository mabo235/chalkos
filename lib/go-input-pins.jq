# Git pseudo-versions encode a UTC timestamp and a 12-digit commit prefix.
# A prerelease tag can itself contain several hyphens.
def pseudo:
  test("^v[0-9]+\\.(0\\.0-|[0-9]+\\.[0-9]+-([^+]*\\.)?0\\.)[0-9]{14}-[a-f0-9]{12}$");

def matches($version; $rev; $ref):
  # Go adds this suffix to versions of modules without a major-version path.
  ($version | rtrimstr("+incompatible")) as $want |
  if $want | pseudo then
    $rev[:12] == ($want | split("-")[-1])
  else
    $ref == $want
  end;

# Input names and lock node IDs can differ when a dependency pins another
# version of the same input. Only the root's direct edge selects the pin.
def checkInput($graph; $input; $name; $want):
  $graph.nodes[$graph.root].inputs[$input] as $id |
  if ($id | type) != "string" then
    error("flake.lock needs a direct input for " + $name)
  else
    $graph.nodes[$id] as $node |
    $node.locked.rev as $rev |
    ($node.original.ref // $node.original.rev) as $ref |
    if ($rev | type) != "string" or $rev == "" then
      error("flake.lock is missing a locked revision for " + $name)
    elif matches($want; $rev; $ref) then true
    else
      error("go.mod requires \($name) \($want), but flake.lock pins \($rev) (\($ref)). Move both pins together.")
    end
  end;

def check($mod; $graph):
  .key as $module | .value as $pin |
  ($mod.Require // [] | map(select(.Path == $module))) as $requirements |
  ($module + " (flake input " + $pin.input + ")") as $name |
  if ($requirements | length) == 0 then
    if $pin.required then error("go.mod is missing required module " + $name) else true end
  elif ($requirements | length) != 1 then
    error("go.mod has multiple requirements for " + $name)
  else
    $requirements[0].Version as $want |
    if any($mod.Replace[]?; .Old.Path == $module and (.Old.Version == null or .Old.Version == $want)) then
      error("go.mod replaces " + $name + ", cannot verify its pin")
    else
      checkInput($graph; $pin.input; $name; $want)
    end
  end;

. as $mod | all($pins | to_entries[]; check($mod; $lock[0]))
