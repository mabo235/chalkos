package sdk_test

import (
	"errors"
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/check"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/ociimage"
	"github.com/chalkos-dev/chalkos/pkg/sdk"
)

// rackArtifact stands in for the result of ociimage.Read. Only the part of
// the Rack schema needed for these offline checks is included.
func rackArtifact() *ociimage.Artifact {
	return &ociimage.Artifact{
		Header: ociimage.Header{Platform: "metal"},
		Contract: ociimage.Contract{Schemas: map[string][]byte{
			"rack.example.org_v1alpha1_Rack.json": []byte(`{
   "x-chalkos-kind":{"group":"rack.example.org","version":"v1alpha1","kind":"Rack"},
   "type":"object","required":["spec"],
   "properties":{"spec":{"type":"object","required":["location"],
     "properties":{"location":{"type":"string","minLength":1}}}}
 }`),
		}},
	}
}

func ExampleArtifactContract() {
	contract, err := sdk.ArtifactContract(nil, rackArtifact())
	if err != nil {
		panic(err)
	}
	for _, kind := range contract.Image.Schemas.Kinds() {
		fmt.Println(contract.Platform, kind.APIVersion, kind.Kind)
	}
	// Output: metal rack.example.org/v1alpha1 Rack
}

func ExampleContract_Checker() {
	contract, err := sdk.ArtifactContract(nil, rackArtifact())
	if err != nil {
		panic(err)
	}
	image, err := contract.Checker()
	if err != nil {
		panic(err)
	}
	docs, err := config.Parse(strings.NewReader(`apiVersion: rack.example.org/v1alpha1
kind: Rack
metadata: {name: rack}
spec: {location: rack-a/u12}
`))
	if err != nil {
		panic(err)
	}
	checked, err := image.CheckRedacted(config.Redact(docs))
	if err != nil {
		panic(err)
	}
	if err := sdk.CheckRules(contract, checked, config.Redacted{}, "server1"); err != nil {
		panic(err)
	}
	fmt.Println(checked.Len())
	// Output: 1
}

func ExampleRefused() {
	contract, err := sdk.ArtifactContract(nil, rackArtifact())
	if err != nil {
		panic(err)
	}
	image, err := contract.Checker()
	if err != nil {
		panic(err)
	}
	docs, err := config.Parse(strings.NewReader(`apiVersion: rack.example.org/v1alpha1
kind: Rack
metadata: {name: rack}
spec: {location: ""}
`))
	if err != nil {
		panic(err)
	}
	_, err = image.CheckRedacted(config.Redact(docs))
	var refusal *check.Refusal
	if errors.As(err, &refusal) {
		fmt.Println(refusal.Stage, sdk.Refused(err))
	}
	// Output: config true
}
