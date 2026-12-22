package chalkd

import (
	"context"
	"testing"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/arch"
	"github.com/chalkos-dev/chalkos/pkg/contract"
	"github.com/chalkos-dev/chalkos/pkg/flavor"
)

// chalktestSystemFacts is the path of the flavor facts file within an image's NixOS system.
const chalktestSystemFacts = "etc/chalkos/" + contract.FlavorFactsFile

// withFacts writes facts as the flavor-facts.json in the contract of s's running image.
func withFacts(t *testing.T, s *Server, facts string) {
	t.Helper()
	writeContract(t, s, contract.FlavorFactsFile, facts)
}

// Info and Contract return the image's flavor, or an empty one for a plain image.
func TestInfoAndContractNameTheFlavor(t *testing.T) {
	for _, want := range []string{flavor.None, "chalktest"} {
		s, _ := newTestServer(t, normal, vda)
		s.Flavor = want
		info, err := s.Info(context.Background(), &nodev1.InfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if info.Architecture != arch.Native().Name {
			t.Errorf("architecture %q, want %q", info.Architecture, arch.Native().Name)
		}
		contract, err := s.Contract(context.Background(), &nodev1.ContractRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if info.Flavor != want || contract.Flavor != want {
			t.Errorf("flavor %q in Info and %q in Contract, want %q", info.Flavor, contract.Flavor, want)
		}
	}
}
