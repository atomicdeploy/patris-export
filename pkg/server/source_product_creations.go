package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const (
	sourceProductCreationsSchema       = "patris.source-product-creations/v2"
	sourceProductLifecycleSchema       = "patris.source-product-creations/v3"
	sourceProductCreationsLegacySchema = "patris.source-product-creations/v1"
	sourceProductCreationsLimit        = 36 << 20
)

var (
	errSourceProductCreations          = errors.New("source_product_creations_unavailable")
	errSourceProductCreationsLegacyIDs = errors.New("source_product_creations_legacy_prefixed_ids: existing capture journal was not modified; keep capture disabled until reconciliation")
	errSourceProductLifecycleScope     = errors.New("source_product_lifecycle_scope_mismatch: existing capture journal was not modified")
)

// sourceProductCreations is owned by sourceDeliveryOutbox.mu. Its file is
// separate so older binaries can still open the existing catalog outbox.
type sourceProductCreations struct {
	path      string
	state     sourceProductCreationsState
	captured  int
	lifecycle *sourceLifecycleBinding
}

type sourceProductCreationsState struct {
	Schema         string `json:"schema"`
	SourceID       string `json:"source_id"`
	Dataset        string `json:"dataset"`
	LifecycleScope string `json:"lifecycle_scope,omitempty"`
	// Null values are silently recorded identities. Non-null values represent
	// immutable first observations awaiting a future broker handoff.
	Seen map[string]*sourceProductCreation `json:"seen"`
}

type sourceProductCreation struct {
	EventID         string                 `json:"event_id"`
	SourceRevision  string                 `json:"source_revision"`
	SnapshotEventID string                 `json:"snapshot_event_id"`
	ObservedAt      time.Time              `json:"source_observed_at"`
	Delivery        *sourceLifecycleRecord `json:"lifecycle,omitempty"`
}

func openSourceProductCreations(path string) (*sourceProductCreations, error) {
	return openSourceProductCreationsWithLifecycle(path, nil)
}

func openSourceProductCreationsWithLifecycle(path string, binding *sourceLifecycleBinding) (*sourceProductCreations, error) {
	if binding != nil {
		if !binding.valid() {
			return nil, errSourceProductLifecycleScope
		}
		owned := *binding
		owned.channels = slices.Clone(binding.channels)
		binding = &owned
	}
	journal := &sourceProductCreations{path: path, lifecycle: binding}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return journal, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > sourceProductCreationsLimit {
		return nil, errSourceProductCreations
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errSourceProductCreations
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, sourceProductCreationsLimit+1))
	if err != nil || len(data) > sourceProductCreationsLimit {
		return nil, errSourceProductCreations
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&journal.state) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errSourceProductCreations
	}
	// An earlier opt-in draft stored prefixed IDs. Changing one in place
	// changes its identity to a consumer and can cause a second delivery.
	if journal.state.Schema == sourceProductCreationsLegacySchema {
		return nil, errSourceProductCreationsLegacyIDs
	}
	if !validSourceProductCreations(journal.state) {
		return nil, errSourceProductCreations
	}
	if binding == nil && journal.state.Schema != sourceProductCreationsSchema ||
		binding != nil && (journal.state.Schema != sourceProductLifecycleSchema || journal.state.LifecycleScope != binding.scope) {
		return nil, errSourceProductLifecycleScope
	}
	for _, event := range journal.state.Seen {
		if event != nil {
			journal.captured++
		}
	}
	return journal, nil
}

func validSourceProductCreations(state sourceProductCreationsState) bool {
	lifecycle := state.Schema == sourceProductLifecycleSchema
	if (!lifecycle && (state.Schema != sourceProductCreationsSchema || state.LifecycleScope != "")) ||
		(lifecycle && !validLifecycleText(state.LifecycleScope)) || state.Seen == nil || !validDiscoveryKey(state.SourceID) || !validDiscoveryKey(state.Dataset) {
		return false
	}
	for code, event := range state.Seen {
		if !validDiscoveryKey(code) {
			return false
		}
		if event != nil {
			if event.EventID != sourceProductCreationID(state.SourceID, state.Dataset, code) || event.ObservedAt.IsZero() ||
				!validDiscoveryDigest(event.SourceRevision) || !validDiscoveryDigest(event.SnapshotEventID) ||
				(lifecycle && !event.Delivery.valid(state, code, event)) || (!lifecycle && event.Delivery != nil) {
				return false
			}
		}
	}
	return true
}

func validDiscoveryKey(key string) bool {
	return key != "" && len(key) <= 191 && strings.TrimSpace(key) == key
}

func validDiscoveryDigest(value string) bool {
	digest, ok := strings.CutPrefix(value, "sha256:")
	if !ok || len(digest) != sha256.Size*2 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// Source revisions and timestamps are evidence, not the creation identity.
// Canonical exact strings are encoded as a tuple, without delimiter ambiguity
// or numeric conversion of Product Code (which could strip leading zeroes).
func sourceProductCreationID(sourceID, dataset, code string) string {
	data, _ := json.Marshal([4]string{"product.created", sourceID, dataset, code})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// observe uses the full, verified snapshot from the catalog outbox. Local
// delta tombstones are used only to suppress false creations on reappearance.
// The watcher supplies this synchronously before publication. No caller can
// turn an inbound network replay or a manual dispatch into a new observation.
func (journal *sourceProductCreations) observe(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt time.Time) error {
	return journal.observeAt(snapshot, deleted, observedAt, observedAt)
}

func (journal *sourceProductCreations) observeAt(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt, committedAt time.Time) error {
	seed := journal.state.Seen == nil
	candidate := journal.state
	if seed {
		candidate = sourceProductCreationsState{
			Schema: sourceProductCreationsSchema, SourceID: snapshot.Source.ID,
			Dataset: snapshot.Source.Dataset, Seen: make(map[string]*sourceProductCreation),
		}
		if journal.lifecycle != nil {
			candidate.Schema = sourceProductLifecycleSchema
			candidate.LifecycleScope = journal.lifecycle.scope
		}
	} else if candidate.SourceID != snapshot.Source.ID || candidate.Dataset != snapshot.Source.Dataset {
		return errSourceProductCreations
	}
	additions := make(map[string]*sourceProductCreation)
	captured := 0
	record := func(code string, create bool) {
		if _, ok := candidate.Seen[code]; ok {
			return
		}
		if _, ok := additions[code]; ok {
			return
		}
		additions[code] = nil
		if !seed && create {
			captured++
			additions[code] = &sourceProductCreation{
				EventID:        sourceProductCreationID(candidate.SourceID, candidate.Dataset, code),
				SourceRevision: snapshot.Source.Revision, SnapshotEventID: snapshot.EventID,
				ObservedAt: observedAt.UTC(),
			}
		}
	}
	// Mark every already-observed protected identity silently. Resolving a
	// classification or quarantine later is not a new product creation.
	for _, category := range snapshot.Categories {
		record(category.CategoryCode, false)
	}
	for _, codes := range [][]string{snapshot.ExcludedCodes, snapshot.QuarantinedCodes} {
		for _, code := range codes {
			record(code, false)
		}
	}
	for _, tombstone := range deleted {
		if tombstone.Deleted {
			record(tombstone.ProductCode, false)
		}
	}
	for _, product := range snapshot.Products {
		record(product.ProductCode, true)
	}
	if !seed && len(additions) == 0 {
		return nil
	}
	if journal.lifecycle != nil {
		for code, event := range additions {
			if event != nil {
				event.Delivery = newSourceLifecycleRecord(candidate, code, event, committedAt, journal.lifecycle.channels)
			}
		}
	}
	candidate.Seen = maps.Clone(candidate.Seen)
	maps.Copy(candidate.Seen, additions)
	if err := journal.persist(candidate); err != nil {
		return err
	}
	journal.captured += captured
	return nil
}

func (journal *sourceProductCreations) persist(candidate sourceProductCreationsState) error {
	if !validSourceProductCreations(candidate) {
		return errSourceProductCreations
	}
	if err := persistSourceDeliveryState(journal.path, ".source-product-creations-*.tmp", candidate, sourceProductCreationsLimit, errSourceProductCreations); err != nil {
		return err
	}
	journal.state = candidate
	return nil
}
