package chalkd

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	nodev1 "github.com/chalkos-dev/chalkos/pkg/api/node/v1"
	"github.com/chalkos-dev/chalkos/pkg/chalkd/rpc"
	"github.com/chalkos-dev/chalkos/pkg/client"
	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/storage"
)

// holdPending stores docs as the node's pending config, replacing any earlier one. It is used for
// staged config when no image is staged. No image can check the config yet, so chalkd only parses
// it. The next upgrade checks it and writes it to the new image's slot. A dry run stores nothing.
//
// A fallback secret is refused, because it would stay on STATE for an unknown time. The upgrade
// that adds an encrypted volume must carry it. The caller holds s.mu and s.upgrading, so no upgrade
// reads the pending config while it is replaced.
func (s *Server) holdPending(m *nodev1.ApplyConfigRequest, docs []config.Document) (*nodev1.ApplyConfigResponse, error) {
	if m.FallbackSecret != "" {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "no image is staged, so the config is held pending for the next upgrade, which is stored without the fallback secret; the upgrade that adds an encrypted volume carries it")
	}
	if len(docs) == 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "the config holds no documents")
	}
	if err := secretValues(docs); err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "%w", err)
	}
	version, err := config.Hash(docs)
	if err != nil {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "hash the config: %w", err)
	}
	if m.DryRun {
		return &nodev1.ApplyConfigResponse{Pending: &nodev1.PendingConfig{Version: version}}, nil
	}
	p, err := s.storePending(slot.Stored{Delivered: docs, Version: version})
	if err != nil {
		return nil, err
	}
	return &nodev1.ApplyConfigResponse{Pending: p}, nil
}

// secretValues refuses a Secret whose spec.data is not an object of strings. No schema checks a
// pending config, and Redact replaces a value of another type with that type's zero value. Two
// configs that differ only in such a value would then get the same version.
func secretValues(docs []config.Document) error {
	for _, d := range docs {
		if !d.IsSecret() {
			continue
		}
		spec, ok := d.Object["spec"].(map[string]any)
		if !ok {
			return fmt.Errorf("%s: spec: a Secret's spec is an object", d)
		}
		data, ok := spec["data"].(map[string]any)
		if !ok && spec["data"] != nil {
			return fmt.Errorf("%s: spec.data: a Secret's data is an object of strings", d)
		}
		for _, k := range slices.Sorted(maps.Keys(data)) {
			if _, ok := data[k].(string); !ok {
				return fmt.Errorf("%s: spec.data.%s: a Secret's value is a string", d, k)
			}
		}
	}
	return nil
}

// storePending stores next as the node's pending config, replacing any earlier one. next has the
// config as delivered and its version. The result is what Status reports. The caller holds s.mu and
// s.upgrading.
func (s *Server) storePending(next slot.Stored) (*nodev1.PendingConfig, error) {
	if err := slot.Write(slot.Pending(s.Loader.Slots), slot.Stored{Delivered: next.Delivered, Version: next.Version}); err != nil {
		return nil, fmt.Errorf("store the pending config: %w", err)
	}
	log.Printf("config %s is held pending for the next upgrade, unchecked", next.Version)
	p, err := s.pendingConfig()
	if err != nil {
		// The slot has the new config despite the error.
		return nil, &slot.ReplacedError{Err: err}
	}
	return p, nil
}

// discardPending removes the node's pending config. The response has the removed config, if there
// was one. The caller holds s.mu and s.upgrading.
func (s *Server) discardPending(m *nodev1.ApplyConfigRequest) (*nodev1.ApplyConfigResponse, error) {
	if !m.Staged || m.Config != "" || m.DryRun || m.FallbackSecret != "" || m.Materials != nil || len(m.NodeCertificate) > 0 || len(m.NodeKey) > 0 || m.Trust != nil || m.Try != nil || len(m.IgnoreUnits) > 0 {
		return nil, rpc.Errorf(connect.CodeInvalidArgument, "discard_pending goes with staged alone")
	}
	p, err := s.pendingConfig()
	if err != nil {
		return nil, err
	}
	if err := slot.Remove(slot.Pending(s.Loader.Slots)); err != nil {
		return nil, fmt.Errorf("remove the pending config: %w", err)
	}
	if p != nil {
		log.Printf("the pending config %s is dropped", p.Version)
	}
	return &nodev1.ApplyConfigResponse{Pending: p}, nil
}

// pendingConfig returns the version of the node's pending config and when it was stored, or nil if
// there is none.
func (s *Server) pendingConfig() (*nodev1.PendingConfig, error) {
	dir := slot.Pending(s.Loader.Slots)
	version, err := slot.Version(dir)
	if err != nil {
		return nil, fmt.Errorf("read the pending config's version: %w", err)
	}
	if version == "" {
		return nil, nil
	}
	// Status reads without s.mu, so an upgrade or discard may remove the pending config between the
	// two reads. It then counts as gone. Otherwise it would be reported as stored at the zero time.
	since, ok, err := slot.Written(dir)
	if err != nil {
		return nil, fmt.Errorf("read when the pending config was stored: %w", err)
	}
	if !ok {
		return nil, nil
	}
	return &nodev1.PendingConfig{Version: version, Since: timestamppb.New(since)}, nil
}

// configSource is where the config for an upgrade's image comes from.
type configSource int

const (
	// fromUpgrade is the config sent with the upgrade.
	fromUpgrade configSource = iota
	// fromPending is the node's pending config.
	fromPending
	// fromRunning is the running slot's config.
	fromRunning
)

// imageConfig is the config for the image that an upgrade installs.
type imageConfig struct {
	docs []config.Document
	from configSource
	// pending is the version of the node's pending config, whether it is used or not. It is empty
	// if there is none.
	pending string
}

// upgradeConfig returns the config for the image an upgrade installs. It uses the first that
// exists: text, which was sent with the upgrade, the node's pending config, or the running slot's
// documents as delivered. The caller holds s.mu.
func (s *Server) upgradeConfig(text string) (imageConfig, error) {
	stored, held, err := slot.Read(slot.Pending(s.Loader.Slots))
	if err != nil {
		return imageConfig{}, fmt.Errorf("read the pending config: %w", err)
	}
	c := imageConfig{pending: stored.Version}
	switch {
	case text != "":
		if c.docs, err = config.Parse(strings.NewReader(text)); err != nil {
			return imageConfig{}, rpc.Errorf(connect.CodeInvalidArgument, "parse the config: %w", err)
		}
		return c, nil
	case held:
		c.docs, c.from = stored.Delivered, fromPending
		return c, nil
	}
	_, running, found, err := s.runningSlot()
	if err != nil {
		return imageConfig{}, err
	}
	if !found || len(running.Delivered) == 0 {
		return imageConfig{}, errors.New("the node holds no config to carry over to the image; upgrade with the config from cluster files, which needs the admin role")
	}
	c.docs, c.from = running.Delivered, fromRunning
	return c, nil
}

// refused returns the error for an upgrade whose image refused the config c because of err. It says
// where the config came from and what to do about it. name is the node's name.
func (c imageConfig) refused(err error, name string) error {
	switch c.from {
	case fromUpgrade:
		return err
	case fromRunning:
		return fmt.Errorf("the node's config does not suit the image: %w; upgrade with config the image accepts, from cluster files, which needs the admin role", err)
	}
	// A pending config is stored without the fallback secret. Only an upgrade that sends its own
	// config can also send the secret.
	if client.IsReason(err, storage.ReasonNoFallbackSecret) {
		return fmt.Errorf("the pending config %s does not suit the image: %w; a pending config is kept without the fallback secret, so upgrade with the config from cluster files, which carries the secret and needs the admin role", c.pending, err)
	}
	return fmt.Errorf("the pending config %s does not suit the image: %w; chalkctl config apply --staged %s replaces it, and chalkctl config discard %s drops it", c.pending, err, name, name)
}

// settlePending removes the pending config after an upgrade staged its image, whether the image
// took that config or replaced it. An upgrade that fails before staging keeps it for the next one.
// If only the activation fails, the config is still removed.
//
// A failed removal is only logged. Status then still shows the pending config, and config discard
// can remove it. The result says what happened to the config, for the upgrade's response. It is nil
// if there was none, or if it could not be read, which is logged. The caller holds s.upgrading.
func (s *Server) settlePending(c imageConfig, rootHash []byte) *nodev1.PendingOutcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.pending == "" {
		// No slot was written, because the node already runs this image or it is the known-good
		// image. The pending config therefore stays.
		p, err := s.pendingConfig()
		if err != nil {
			log.Printf("the upgrade's answer names no pending config: %v", err)
		}
		if p == nil {
			return nil
		}
		return &nodev1.PendingOutcome{Version: p.Version, Fate: nodev1.PendingFate_PENDING_FATE_KEPT}
	}
	kept := &nodev1.PendingOutcome{Version: c.pending, Fate: nodev1.PendingFate_PENDING_FATE_KEPT}
	if err := slot.Remove(slot.Pending(s.Loader.Slots)); err != nil {
		log.Printf("the pending config %s stays, although %x boots next with its config: remove it: %v", c.pending, rootHash, err)
		return kept
	}
	if c.from == fromPending {
		log.Printf("the pending config %s went to %x", c.pending, rootHash)
		return &nodev1.PendingOutcome{Version: c.pending, Fate: nodev1.PendingFate_PENDING_FATE_TAKEN}
	}
	log.Printf("the pending config %s is dropped: the upgrade gave %x other config", c.pending, rootHash)
	return &nodev1.PendingOutcome{Version: c.pending, Fate: nodev1.PendingFate_PENDING_FATE_REPLACED}
}
