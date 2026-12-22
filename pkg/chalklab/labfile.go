package chalklab

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/schema"
)

// defaultLabFile is the lab file in the current directory that chalklab create reads without --lab.
const defaultLabFile = "chalklab.yaml"

// labSchemaFile is the name of the lab file's JSON Schema. It follows the naming of the schemas in
// an image.
const labSchemaFile = "chalklab.chalkos.dev_v1alpha1_Lab.json"

//go:embed chalklab.chalkos.dev_v1alpha1_Lab.json
var labSchema []byte

// labFile is a parsed lab file: its name, its cluster files, and the machine of each node the lab
// runs.
type labFile struct {
	path string
	// name is the lab file's metadata.name. The lab's state directory has the same name.
	name string
	// fleetFile is the absolute path of the cluster files, from spec.fleet.
	fleetFile string
	nodes     map[string]labMachine
}

// labMachine is a node's VM as described in a lab file. Zero values mean the defaults.
type labMachine struct {
	MAC    string `json:"mac"`
	Memory int    `json:"memory"`
	CPUs   int    `json:"cpus"`
	Disks  []struct {
		Size   string `json:"size"`
		Serial string `json:"serial"`
	} `json:"disks"`
	Forwards []int `json:"forwards"`
}

// readLabFile reads a lab file and checks it against its schema. The path of the cluster files is
// relative to the lab file.
func readLabFile(path string) (*labFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	docs, err := config.Parse(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("%s holds %d documents; a lab file is one", path, len(docs))
	}
	s, err := schema.LoadFiles(map[string][]byte{labSchemaFile: labSchema})
	if err != nil {
		return nil, err
	}
	if err := s.Validate(docs[0].Object); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var spec struct {
		File  string                `json:"file"`
		Nodes map[string]labMachine `json:"nodes"`
	}
	if err := docs[0].DecodeSpec(&spec); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	inv := spec.File
	if !filepath.IsAbs(inv) {
		abs, err := filepath.Abs(filepath.Join(filepath.Dir(path), inv))
		if err != nil {
			return nil, err
		}
		inv = abs
	}
	return &labFile{path: path, name: docs[0].Name, fleetFile: inv, nodes: spec.Nodes}, nil
}
