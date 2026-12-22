# The kinds every image accepts: the node's host name, secrets, OCI registries with credentials and
# mirrors, storage and time. chalkd translates them into the node's identity. Flavors declare their
# kinds in their own modules.
{
  imports = [
    ./core.nix
    ./oci.nix
    ./storage.nix
    ./time.nix
  ];
}
