package chalkd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/materials"
	"github.com/chalkos-dev/chalkos/pkg/tool/systemctl"
)

// materialsDir returns the materials directory of a node that mounts STATE at stateDir.
func materialsDir(stateDir string) string { return filepath.Join(stateDir, "materials") }

// planMaterials checks delivered materials before the node changes. Each must be delivered only
// once and must be valid for its type. It must be the node issuer or be declared with that type in
// declared, the image's secrets.json. If the node already has materials in the directory held, the
// new ones must be of the same cluster. An install creates a new STATE, so it passes no held.
//
// planMaterials returns a function that writes the materials to the STATE mounted at a directory.
// It is nil if there are none.
func planMaterials(m *nodev1.Materials, declared []byte, held string) (func(stateDir string) error, error) {
	if m == nil {
		return nil, nil
	}
	var d materials.Declarations
	if declared != nil {
		decoded, err := materials.Decode(declared)
		if err != nil {
			return nil, fmt.Errorf("the image's %w", err)
		}
		d = *decoded
	}
	var undeclared []string
	seen := map[string]bool{}
	for _, mat := range m.GetMaterials() {
		if seen[mat.GetName()] {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "the material %s is delivered twice", mat.GetName())
		}
		seen[mat.GetName()] = true
		want, ok := materials.Type(""), false
		switch decl, isMaterial := d.Materials[mat.GetName()]; {
		case mat.GetName() == materials.NodeIssuer:
			want, ok = materials.X509CA, true
		case isMaterial:
			want, ok = decl.Type, true
		default:
			_, ok = d.Leaves[mat.GetName()]
			want = materials.Leaf
		}
		if !ok {
			undeclared = append(undeclared, mat.GetName())
			continue
		}
		if materials.Type(mat.GetType()) != want {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "the material %s is %s, which the image declares %s", mat.GetName(), mat.GetType(), want)
		}
		if _, err := materials.FilesOf(mat); err != nil {
			return nil, rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
		}
	}
	if len(undeclared) > 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the materials name %s, which the image does not declare", strings.Join(slices.Sorted(slices.Values(undeclared)), ", "))
	}
	if m.GetCluster() == "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the materials name no cluster")
	}
	switch index, err := materials.ReadIndex(held); {
	case held == "", errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case index.Cluster != m.GetCluster():
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the node holds the materials of cluster %s; a node moves to another cluster by a reinstall", index.Cluster)
	case m.GetStoreVersion() < index.StoreVersion:
		return nil, rpc.Errorf(connect.CodeFailedPrecondition, "the node holds materials of store version %d, newer than the delivered ones' %d; deliver them from the current secrets file", index.StoreVersion, m.GetStoreVersion())
	}
	return func(stateDir string) error {
		if err := materials.Write(materialsDir(stateDir), m); err != nil {
			return fmt.Errorf("keep the materials: %w", err)
		}
		return nil
	}, nil
}

// materialsStatus returns what Status reports about the node's materials, or nil if it has none. If
// the node cannot tell which granted units are pending, it reports only the error, because the
// materials may not be in use.
func (s *Server) materialsStatus(ctx context.Context) (*nodev1.MaterialsStatus, error) {
	index, err := materials.ReadIndex(materialsDir(s.Paths.StateDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st := index.Status()
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	pending, err := s.pendingUnits(ctx)
	if err != nil {
		return nil, fmt.Errorf("read which granted units run with their files: %w", err)
	}
	for _, u := range pending {
		st.PendingUnits = append(st.PendingUnits, u.Unit)
	}
	return st, nil
}

// pendingUnits returns the granted units that do not run with their current granted files, by name.
// A unit is pending in these cases:
//   - Its granted files differ from the node's materials, as after an interrupted grant.
//   - It failed.
//   - It runs, or is starting or stopping, but began to start before its files last changed.
//
// A unit reads its credentials after it began to start. InactiveExitTimestampMonotonic is therefore
// the earliest time it can have read them. An inactive unit with current files is not pending:
// try-restart does not start it, and it reads its files when it starts.
func (s *Server) pendingUnits(ctx context.Context) ([]systemctl.UnitStart, error) {
	units, err := s.Loader.GrantedUnits()
	if err != nil || len(units) == 0 {
		return nil, err
	}
	stale, err := s.Loader.StaleGrants()
	if err != nil {
		return nil, err
	}
	starts, err := systemctl.Started(ctx, s.Run, units)
	if err != nil {
		return nil, err
	}
	var pending []systemctl.UnitStart
	for _, u := range starts {
		changed, err := materials.Changed(s.Loader.RunDir, u.Unit)
		if err != nil {
			return nil, err
		}
		switch {
		case slices.Contains(stale, u.Unit), u.ActiveState == "failed":
			pending = append(pending, u)
		case u.ActiveState == "inactive":
		case u.Since <= changed:
			pending = append(pending, u)
		}
	}
	return pending, nil
}
