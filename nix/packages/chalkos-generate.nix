# chalkos-generate runs controller-gen on the Kubernetes API types and writes their deepcopy
# methods, pkg/fleet/v1alpha1/zz_generated.deepcopy.go. nix run .#generate runs it in the
# repository's root. The check deepcopy-generated runs it on the source and fails if the tracked
# file differs. The CRDs and the API reference of these types are generated in the repository of the
# chalkos controller, which serves them.
{
  writeShellApplication,
  go,
  kubernetes-controller-tools,
}:
writeShellApplication {
  name = "chalkos-generate";
  runtimeInputs = [
    go
    kubernetes-controller-tools
  ];
  text = ''
    if [ ! -f go.mod ] || [ ! -d pkg/fleet/v1alpha1 ]; then
      echo "chalkos-generate: run it in the repository's root" >&2
      exit 1
    fi
    controller-gen object paths=./pkg/fleet/v1alpha1/...
  '';
}
