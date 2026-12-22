package kube

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/fleet"
	"github.com/chalkos-dev/chalkos/pkg/sdk/secretsource"
)

// Export is what chalkctl cluster export writes for one cluster's objects:
//
//   - File is the chalkos.yaml.
//   - Values holds the values that the Secret documents' kubernetes:// sources named. It is the
//     JSON of the values file: {"<machineconfig>": {"<document>": {"<key>": "<value>"}}}.
//   - MachineConfigs names the MachineConfigs the file was written from.
//   - Secrets names the Secrets the values were read from.
//   - Images maps the image names to their pinned references.
type Export struct {
	File           []byte
	Values         map[string]map[string]map[string]string
	MachineConfigs []string
	Secrets        []string
	Images         map[string]string
}

// EndpointsConfigName returns the name of the MachineConfig that export creates for the cluster's
// Endpoint objects. It comes first in the Cluster's configs.
func EndpointsConfigName(cluster string) string { return cluster + "-endpoints" }

// Files returns the cluster files for the objects as one chalkos.yaml. It contains, in this order:
//
//   - the guard;
//   - the Cluster, with each image pinned to the digest the controller resolved, and with secrets
//     as its secrets file;
//   - its pools with their inline machines, and the Machines no pool owns;
//   - the MachineConfigs the cluster names, with their documents.
//
// The Endpoint objects become the MachineConfig EndpointsConfigName, first in the Cluster's
// configs.
//
// Each kubernetes:// source of a Secret document becomes
// valuesURI#/<machineconfig>/<document>/<key>, such as age://values.age#/lab-bgp/bgp/password. It
// resolves against the directory of chalkos.yaml. Its value is read through values and put into
// Values.
func (o Objects) Files(secrets, valuesURI string, values secretsource.Resolver) (Export, error) {
	cluster := o.Cluster.Name
	ex := Export{Values: map[string]map[string]map[string]string{}, Images: map[string]string{}}
	located, err := o.Documents()
	if err != nil {
		return Export{}, err
	}
	var objects, configs []any
	if len(o.Endpoints) > 0 {
		name := EndpointsConfigName(cluster)
		for _, l := range located {
			if l.Doc.Kind == fleet.KindMachineConfig && l.Doc.Name == name {
				return Export{}, fmt.Errorf("the cluster names the MachineConfig %s, the name export gives the MachineConfig of its Endpoint objects; rename it", name)
			}
		}
		endpoints, err := o.EndpointDocuments()
		if err != nil {
			return Export{}, err
		}
		var docs []any
		for _, d := range endpoints {
			docs = append(docs, d.Object)
		}
		configs = append(configs, machineConfigObject(name, docs))
		spec := located[0].Doc.Object["spec"].(map[string]any)
		refs, _ := spec["configs"].([]any)
		spec["configs"] = append([]any{map[string]any{"name": name}}, refs...)
	}
	for _, l := range located {
		spec := l.Doc.Object["spec"].(map[string]any)
		switch l.Doc.Kind {
		case fleet.KindCluster:
			if err := o.pinImages(spec, ex.Images); err != nil {
				return Export{}, err
			}
			spec["secrets"] = map[string]any{"file": map[string]any{"path": secrets}}
		case fleet.KindMachineConfig:
			docs, _ := spec["documents"].([]any)
			for _, item := range docs {
				if err := ex.sources(l.Doc.Name, item.(map[string]any), valuesURI, values); err != nil {
					return Export{}, fmt.Errorf("MachineConfig %s: %w", l.Doc.Name, err)
				}
			}
			ex.MachineConfigs = append(ex.MachineConfigs, l.Doc.Name)
			configs = append(configs, l.Doc.Object)
			continue
		}
		objects = append(objects, l.Doc.Object)
	}
	out := bytes.NewBufferString(fleet.Guard + "\n---\n")
	if err := config.DumpYAML(out, append(objects, configs...)...); err != nil {
		return Export{}, err
	}
	ex.File = out.Bytes()
	return ex, nil
}

// machineConfigObject returns a MachineConfig cluster document with the given name and documents.
func machineConfigObject(name string, docs []any) map[string]any {
	return map[string]any{
		"apiVersion": fleet.APIVersion, "kind": fleet.KindMachineConfig,
		"metadata": map[string]any{"name": name}, "spec": map[string]any{"documents": docs},
	}
}

// pinImages replaces each image in the Cluster's spec with a reference pinned to the digest the
// controller resolved, and records it in pinned. It fails if the controller has not resolved the
// image, or resolved it from a reference other than the one now in the spec.
func (o Objects) pinImages(spec map[string]any, pinned map[string]string) error {
	images, _ := spec["images"].(map[string]any)
	for _, n := range slices.Sorted(maps.Keys(images)) {
		ref := o.Cluster.Spec.Images[n].Source.OCI
		resolved, ok := o.Cluster.Status.Images[n]
		if !ok || resolved.Digest == "" || resolved.Reference != ref {
			return fmt.Errorf("Cluster %s: the controller has not resolved the image %s, %s, to a digest yet; wait until status.images names it", o.Cluster.Name, n, ref)
		}
		r, err := name.ParseReference(ref)
		if err != nil {
			return fmt.Errorf("Cluster %s: image %s: %w", o.Cluster.Name, n, err)
		}
		pinned[n] = r.Context().Digest(resolved.Digest).String()
		images[n] = map[string]any{"source": map[string]any{"oci": pinned[n]}}
	}
	return nil
}

// sources rewrites the kubernetes:// sources of d, a document of the MachineConfig mc, if d is a
// Secret document. Each becomes valuesURI#/<mc>/<document>/<key>, and its value, read through
// values, goes into ex.Values.
func (ex *Export) sources(mc string, d map[string]any, valuesURI string, values secretsource.Resolver) error {
	doc := config.FromObject(d)
	if !doc.IsSecret() {
		return nil
	}
	spec, _ := d["spec"].(map[string]any)
	sources, _ := spec["sources"].(map[string]any)
	for _, k := range slices.Sorted(maps.Keys(sources)) {
		uri, _ := sources[k].(string)
		if !strings.HasPrefix(uri, "kubernetes://") {
			continue
		}
		v, err := values.Value(uri, "")
		if err != nil {
			return fmt.Errorf("Secret %s: key %s: %w", doc.Name, k, err)
		}
		if ex.Values[mc] == nil {
			ex.Values[mc] = map[string]map[string]string{}
		}
		if ex.Values[mc][doc.Name] == nil {
			ex.Values[mc][doc.Name] = map[string]string{}
		}
		ex.Values[mc][doc.Name][k] = v
		if secret, _, _ := strings.Cut(strings.TrimPrefix(uri, "kubernetes://"), "/"); !slices.Contains(ex.Secrets, secret) {
			ex.Secrets = append(ex.Secrets, secret)
		}
		sources[k] = valuesURI + "#/" + pointerToken(mc) + "/" + pointerToken(doc.Name) + "/" + pointerToken(k)
	}
	return nil
}

// pointerToken escapes s as a reference token of a JSON Pointer.
func pointerToken(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

// Value resolves a source that the export wrote, <values file>#/<machineconfig>/<document>/<key>,
// from Values. It ignores the file name, so the exported config resolves without reading the values
// file.
func (ex Export) Value(uri, _ string) (string, error) {
	_, pointer, _ := strings.Cut(uri, "#")
	tokens := strings.Split(strings.TrimPrefix(pointer, "/"), "/")
	if len(tokens) != 3 {
		return "", fmt.Errorf("%s names no value of the export", uri)
	}
	for i, t := range tokens {
		tokens[i] = strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~")
	}
	v, ok := ex.Values[tokens[0]][tokens[1]][tokens[2]]
	if !ok {
		return "", fmt.Errorf("%s names no value of the export", uri)
	}
	return v, nil
}

// Placeholder returns false, because Value can read every source the export wrote.
func (Export) Placeholder(string) bool { return false }
