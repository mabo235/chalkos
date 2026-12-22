// Package materials handles the managed materials that images declare. It checks that the secrets
// file has them and selects the materials each node receives.
package materials

import (
	"fmt"
	"strings"

	"github.com/chalkos-dev/chalkos/pkg/clustersecrets"
	"github.com/chalkos-dev/chalkos/pkg/materials"
)

// CheckDeclared runs before a command delivers to a cluster's nodes. It refuses an image that
// declares materials the secrets file lacks, and points to chalkctl secrets sync. It also refuses a
// material that the secrets file holds as another type, which a sync cannot fix. It returns a
// warning for each material whose generation parameters changed.
//
// image identifies the image in messages, as <name>@<the first 12 hex digits of its root hash>. Nil
// declarations mean that the image declares nothing, and pass.
func CheckDeclared(s clustersecrets.Secrets, image string, d *materials.Declarations) (warnings []string, err error) {
	if d == nil {
		return nil, nil
	}
	cluster := s.Cluster
	var lacking, otherType []string
	for _, m := range s.Missing(d) {
		if m.What == clustersecrets.OtherType {
			otherType = append(otherType, fmt.Sprintf("%s (%s; %s)", m.Material, m.Type, m.Detail))
		} else {
			lacking = append(lacking, fmt.Sprintf("%s (%s)", m.Material, m.Type))
		}
	}
	if len(otherType) > 0 {
		return nil, fmt.Errorf("cluster %s: the image %s declares materials the secrets file holds as another type:\n  %s. A material keeps its type, so declare a new name; nothing was delivered",
			cluster, image, strings.Join(otherType, ", "))
	}
	if len(lacking) > 0 {
		return nil, fmt.Errorf("cluster %s: the image %s declares materials the secrets file lacks:\n  %s. Generate them with chalkctl secrets sync --cluster %s; nothing was delivered",
			cluster, image, strings.Join(lacking, ", "), cluster)
	}
	for _, c := range s.Adopt(d) {
		warnings = append(warnings, fmt.Sprintf("cluster %s: material %s: generation parameters changed; rotate to adopt them", cluster, c.Material))
	}
	return warnings, nil
}
