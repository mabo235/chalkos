# The example's extensions. Rack adds the Rack kind and a unit that reads it. Hardware adds a kind
# that is rendered into a file for a unit.
{
  imports = [
    ./rack.nix
    ./hardware.nix
  ];
}
