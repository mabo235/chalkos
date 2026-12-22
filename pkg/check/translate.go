package check

import (
	"encoding/json"
	"fmt"

	"github.com/chalkos-dev/chalkos/pkg/config"
	"github.com/chalkos-dev/chalkos/pkg/config/slot"
	"github.com/chalkos-dev/chalkos/pkg/identity"
)

// Translated is a config set that the image accepts: its sorted documents with their defaults, and
// the identity they translate to.
type Translated struct {
	Documents config.Documents
	Identity  identity.Identity
}

// Translate checks docs as the config set of the given node, fills in their defaults and translates
// them into the node's identity. If the image refuses the set, the error is a *Refusal of
// StageConfig.
func (img Image) Translate(node string, docs []config.Document) (Translated, error) {
	set, id, err := config.Translate(node, docs, img.Schemas, img.Target)
	if err != nil {
		return Translated{}, &Refusal{Stage: StageConfig, Message: err.Error()}
	}
	return Translated{Documents: set.Documents(), Identity: id}, nil
}

// Stored returns what the image's config slot stores for docs: the documents as delivered and with
// defaults, their version, and the node's identity. The version is config.Hash of docs, as a client
// computes it. If the image refuses the set, the error is a *Refusal of StageConfig.
func (img Image) Stored(node string, docs []config.Document) (slot.Stored, error) {
	version, err := config.Hash(docs)
	if err != nil {
		return slot.Stored{}, fmt.Errorf("hash the config: %w", err)
	}
	tr, err := img.Translate(node, docs)
	if err != nil {
		return slot.Stored{}, err
	}
	id, err := encodeIdentity(tr.Identity)
	if err != nil {
		return slot.Stored{}, err
	}
	return slot.Stored{Delivered: docs, Documents: tr.Documents, Version: version, Identity: id}, nil
}

// TranslateRedacted is like Translate for redacted documents.
func (img Image) TranslateRedacted(node string, docs config.Redacted) (config.Redacted, identity.Identity, error) {
	set, id, err := config.TranslateRedacted(node, docs, img.Schemas, img.Target)
	if err != nil {
		return config.Redacted{}, identity.Identity{}, &Refusal{Stage: StageConfig, Message: err.Error()}
	}
	return set, id, nil
}

// CheckRedacted checks docs as a set and returns them with their defaults, but does not translate
// them into a node's identity. If the image refuses the set, the error is a *Refusal of
// StageConfig.
func (img Image) CheckRedacted(docs config.Redacted) (config.Redacted, error) {
	set, err := config.CheckRedacted(docs, img.Schemas, img.Target)
	if err != nil {
		return config.Redacted{}, &Refusal{Stage: StageConfig, Message: err.Error()}
	}
	return set, nil
}

// encodeIdentity returns id as JSON.
func encodeIdentity(id identity.Identity) ([]byte, error) {
	data, err := json.Marshal(id)
	if err != nil {
		return nil, fmt.Errorf("encode the identity: %w", err)
	}
	return data, nil
}
