package clustersecrets

import (
	"fmt"
	"time"
)

// Initialized records a cluster's bootstrap: the ID that the flavor's bootstrap returned, such as
// an etcd cluster ID, and the time. Once the secrets file has this record, chalkctl never
// bootstraps the cluster again.
type Initialized struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// SetInitialized records the cluster's bootstrap with the ID at now. Setting the same ID again
// changes nothing. Another ID is refused, because it means that the cluster was created again
// without the secrets file knowing.
func (s *Secrets) SetInitialized(id string, now time.Time) error {
	if id == "" {
		return fmt.Errorf("cluster %s: the bootstrap gave no cluster ID", s.Cluster)
	}
	switch i := s.Initialized; {
	case i != nil && i.ID == id:
		return nil
	case i != nil:
		return fmt.Errorf("cluster %s is recorded as initialized at %s with the ID %s, not %s; chalkctl never bootstraps an initialized cluster again",
			s.Cluster, i.At.UTC().Format(time.RFC3339), i.ID, id)
	}
	s.Initialized = &Initialized{ID: id, At: now.UTC()}
	return nil
}
