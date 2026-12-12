package server

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const trackedWooCrosswalkSchema = "patris.tracked-woo-crosswalk.v1"
const trackedWooAdmissionSchema = "patris.tracked-woo-crosswalk-admission.v1"

// Persist only the exact attempted/accepted identities, never product rows
// or credentials. Capture belongs to a durable tracked observation; its source
// revision is intentionally independent from the transmitted catalog revision.
type sourceTrackedCatalogCapture struct {
	CaptureSnapshotID string `json:"capture_snapshot_id"`
	CaptureRevision   string `json:"capture_revision"`
	CaptureAt         string `json:"capture_at"`
	RecordHash        string `json:"record_hash"`
	FactsSHA          string `json:"facts_sha256"`
}

type sourceTrackedCatalogBinding struct {
	sourceTrackedCatalogCapture
	CatalogEventID    string `json:"catalog_event_id"`
	CatalogRevision   string `json:"catalog_revision"`
	CatalogAt         string `json:"catalog_at"`
	WireSHA           string `json:"wire_sha256"`
	AppliedObservedAt string `json:"applied_observed_at,omitempty"`
}

func (b sourceTrackedCatalogBinding) valid() bool {
	capture, e1 := time.Parse(time.RFC3339Nano, b.CaptureAt)
	catalog, e2 := time.Parse(time.RFC3339Nano, b.CatalogAt)
	observed, e3 := time.Parse(time.RFC3339Nano, b.AppliedObservedAt)
	return e1 == nil && e2 == nil && !catalog.Before(capture) &&
		(b.AppliedObservedAt == "" || (e3 == nil && !observed.Truncate(time.Second).Before(catalog.Truncate(time.Second)))) &&
		validDiscoveryDigest(b.CaptureSnapshotID) && validDiscoveryDigest(b.CaptureRevision) &&
		validDiscoveryDigest(b.RecordHash) && validDiscoveryDigest(b.FactsSHA) &&
		validDiscoveryDigest(b.CatalogEventID) && validDiscoveryDigest(b.CatalogRevision) && validDiscoveryDigest(b.WireSHA)
}

func (h sourceTrackedProductStoredHead) catalogCapture() sourceTrackedCatalogCapture {
	return sourceTrackedCatalogCapture{h.CaptureSnapshotID, h.SourceRevision, h.GeneratedAt, h.RecordHash, h.FactsSHA}
}

func (o *sourceTrackedObservation) catalogCapture() sourceTrackedCatalogCapture {
	return sourceTrackedCatalogCapture{o.SnapshotID, o.SourceRevision, o.GeneratedAt, o.RecordHash, o.factsSHA()}
}

// Only the latest durable change of this exact Code is eligible. A queued
// coalesced observation doesn't have an event ID yet; it can receive an
// attempt pin, but cannot be exported until its exact assigned event is ACKed.
func trackedCatalogCandidate(state sourceProductCreationsState, code string, record *sourceProductCreation) (sourceTrackedCatalogCapture, bool) {
	if record == nil || record.TrackedObserved == nil {
		return sourceTrackedCatalogCapture{}, false // absent, excluded, held, or not under the tracked watcher
	}
	var capture sourceTrackedCatalogCapture
	switch {
	case record.TrackedQueued != nil:
		capture = record.TrackedQueued.catalogCapture()
	case state.TrackedPending != nil && state.TrackedPending.Revision.Code == code:
		p := state.TrackedPending.Revision
		capture = sourceTrackedCatalogCapture{p.Capture.SnapshotID, p.Current.SourceRevision, p.Current.GeneratedAt, p.Current.RecordHash, p.Current.FactsSHA}
	case record.TrackedHead != nil:
		capture = record.TrackedHead.catalogCapture()
	default:
		return sourceTrackedCatalogCapture{}, false
	}
	return capture, validDiscoveryDigest(capture.CaptureSnapshotID) &&
		capture.RecordHash == record.TrackedObserved.RecordHash && capture.FactsSHA == record.TrackedObserved.factsSHA()
}

func trackedWooEvidenceOn(j *sourceProductCreations) bool {
	return j != nil && j.lifecycle != nil && j.lifecycle.native != nil &&
		j.lifecycle.stream != nil && j.lifecycle.stream.trackWooEvidence &&
		j.state.Stream != nil && j.state.Stream.TelegramGranted
}

func changeTrackedCatalogRecord(state *sourceProductCreationsState, cloned *bool, code string, record sourceProductCreation) {
	if !*cloned {
		state.Seen = maps.Clone(state.Seen)
		*cloned = true
	}
	state.Seen[code] = &record
}

func exactTrackedCatalogInput(input, snapshot *canonical.Envelope) bool {
	if input.EventType == "snapshot" {
		return canonical.ValidateEnvelopeIdentity(input) == nil
	}
	if input.EventType != "update" || snapshot == nil || canonical.ValidateEnvelopeIdentity(snapshot) != nil ||
		input.GeneratedAt != snapshot.GeneratedAt || !input.Source.SameIdentity(snapshot.Source) {
		return false
	}
	// The catalog revision names the whole raw snapshot. Reconstruct only
	// the explicitly supplied delta from that verified snapshot, then compare
	// bytes. Never manufacture proof for a row present only in the full view.
	changes := &recorddiff.ChangeSet{KeyField: "product_code"}
	for _, row := range input.Products {
		changes.Added = append(changes.Added, map[string]interface{}{"product_code": row.ProductCode})
	}
	for _, row := range input.DeletedCodes {
		if !row.Deleted {
			return false
		}
		changes.Deleted = append(changes.Deleted, row.ProductCode)
	}
	actual, err := json.Marshal(input)
	if err != nil {
		return false
	}
	expected, err := json.Marshal(canonical.ChangeEnvelope(snapshot, changes))
	return err == nil && bytes.Equal(actual, expected)
}

// Run with the outbox mutex before dispatch and only against the actual
// selected wire envelope. Attached snapshots, a same-SKU last-known row and
// omitted rows in a delta are not proof that the row was transmitted.
func (outbox *sourceDeliveryOutbox) prepareTrackedCatalogLocked(cfg appconfig.Config, entry sourceDeliveryOutboxEntry) bool {
	j := outbox.productCreations
	if !trackedWooEvidenceOn(j) || outbox.state.DestinationKey != j.lifecycle.native.destination || entry.ProtectedCreationLink ||
		sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) {
		return false
	}
	pinned := sourceDeliveryEntryContract(&entry)
	input := sourceDeliveryTransmittedContract(cfg.SendUpdates, entry.Event)
	if input == nil || pinned == nil || input.EventID != pinned.EventID || input.GeneratedAt != pinned.GeneratedAt ||
		!input.Source.SameIdentity(pinned.Source) || input.InputMode != canonical.InputModePatrisInputs ||
		input.Source.ID != j.state.SourceID || input.Source.Dataset != j.state.Dataset || !exactTrackedCatalogInput(input, entry.Event.SnapshotContract) {
		return false
	}
	state := j.state
	cloned, eligible := false, false
	var wireHash string
	for i := range input.Products {
		row := &input.Products[i]
		code := row.ProductCode
		record := state.Seen[code]
		capture, ok := trackedCatalogCandidate(state, code, record)
		if !ok || capture.RecordHash != row.RecordHash || slices.Contains(input.ExcludedCodes, code) ||
			slices.Contains(input.QuarantinedCodes, code) || slices.ContainsFunc(input.DeletedCodes, func(t canonical.Tombstone) bool {
			return t.Deleted && t.ProductCode == code
		}) {
			continue
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			continue
		}
		if _, err := canonical.VerifyProductRecordJSON(encoded); err != nil {
			continue
		}
		if wireHash == "" {
			body, err := updateout.EncodeProductSync(cfg.SendUpdates, entry.Event)
			if err != nil {
				return false
			}
			wireHash = "sha256:" + lifecycleHash(body)
		}
		next := sourceTrackedCatalogBinding{sourceTrackedCatalogCapture: capture, CatalogEventID: input.EventID,
			CatalogRevision: input.Source.Revision, CatalogAt: input.GeneratedAt, WireSHA: wireHash}
		if !next.valid() {
			continue
		}
		if previous := record.TrackedCatalog; previous != nil && previous.CatalogEventID == next.CatalogEventID {
			withoutReceipt := *previous
			withoutReceipt.AppliedObservedAt = ""
			if withoutReceipt == next {
				eligible = true
			}
			continue // never replace the exact provenance reserved for one event ID
		}
		if previous := record.TrackedCatalog; previous != nil {
			last, _ := time.Parse(time.RFC3339Nano, previous.CatalogAt)
			at, _ := time.Parse(time.RFC3339Nano, next.CatalogAt)
			if !at.After(last) {
				continue
			}
		}
		copy := *record
		copy.TrackedCatalog = &next
		changeTrackedCatalogRecord(&state, &cloned, code, copy)
		eligible = true
	}
	if cloned && j.persist(state) != nil {
		return false // no proof, but not a reason to block the ordinary catalog
	}
	return eligible
}

// This only accepts the independently read, exact, native typed receipt. A
// generic HTTP success, projected revision, 404, pending/superseded event or
// future catalog head cannot mark the original mapping applied.
func (outbox *sourceDeliveryOutbox) applyTrackedCatalogReceiptLocked(entry sourceDeliveryOutboxEntry, receipt sourceDeliveryReceiptProbe) {
	j := outbox.productCreations
	input := sourceDeliveryEntryContract(&entry)
	if !trackedWooEvidenceOn(j) || outbox.state.DestinationKey != j.lifecycle.native.destination ||
		sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) ||
		input == nil || validateSourceDeliveryReceiptProbe(receipt, input) != nil ||
		receipt.Status != sourceDeliveryReceiptApplied || receipt.PendingProducts != 0 || receipt.DeferredProducts != 0 ||
		j.state.NativeHead == nil || !j.state.NativeHead.Input.Source.SameIdentity(input.Source) ||
		j.state.NativeHead.Input.EventID != input.EventID || j.state.NativeHead.Input.GeneratedAt != input.GeneratedAt {
		return
	}
	state := j.state
	cloned := false
	for code, record := range state.Seen {
		if record == nil || record.TrackedCatalog == nil || record.TrackedCatalog.AppliedObservedAt != "" {
			continue
		}
		binding := *record.TrackedCatalog
		current, ok := trackedCatalogCandidate(state, code, record)
		if !ok || current != binding.sourceTrackedCatalogCapture || binding.CatalogEventID != input.EventID ||
			binding.CatalogRevision != input.Source.Revision || binding.CatalogAt != input.GeneratedAt {
			continue
		}
		binding.AppliedObservedAt = receipt.ObservedAt
		if !binding.valid() {
			continue
		}
		copy := *record
		copy.TrackedCatalog = &binding
		changeTrackedCatalogRecord(&state, &cloned, code, copy)
	}
	if cloned {
		_ = j.persist(state) // the optional evidence never changes catalog receipt custody
	}
}

type trackedWooCrosswalkUpdate struct {
	EventID        string `json:"event_id"`
	EventSHA       string `json:"event_sha256"`
	SourceRevision string `json:"source_revision"`
	RecordHash     string `json:"record_hash"`
}

type trackedWooCrosswalkSource struct {
	ID      string `json:"id"`
	Dataset string `json:"dataset"`
	Code    string `json:"product_code"`
}

type trackedWooCrosswalkCatalog struct {
	EventID        string `json:"event_id"`
	SourceRevision string `json:"source_revision"`
	GeneratedAt    string `json:"generated_at"`
}

type trackedWooCrosswalkPayload struct {
	Schema    string                      `json:"schema"`
	Namespace string                      `json:"receiver_namespace"`
	Parent    sourceTrackedProductParent  `json:"parent_creation"`
	Update    trackedWooCrosswalkUpdate   `json:"update"`
	Source    trackedWooCrosswalkSource   `json:"source"`
	Capture   sourceTrackedCatalogCapture `json:"capture"`
	Catalog   trackedWooCrosswalkCatalog  `json:"catalog"`
	WireSHA   string                      `json:"catalog_body_sha256"`
	RowHash   string                      `json:"catalog_record_hash"`
	Receipt   sourceDeliveryReceiptProbe  `json:"receipt"`
}

type trackedWooCrosswalkSeal struct {
	Schema  string `json:"schema"`
	Payload []byte `json:"payload_base64"`
	MAC     string `json:"hmac_sha256"`
}

// Read-only handoff for a future authenticated WordPress consumer. There is
// deliberately no ingress, sender, new subscription, or live provider action
// here. Bind the exact bytes with the existing designated Woo source secret;
// no key value leaves its current Patris/WordPress trust boundary.
func (outbox *sourceDeliveryOutbox) trackedWooCrosswalkLocked(cfg appconfig.Config, code string) (trackedWooCrosswalkSeal, bool) {
	j := outbox.productCreations
	secret, err := updateout.ResolveProductSyncSecret(updateout.Normalize(cfg.SendUpdates))
	if !trackedWooEvidenceOn(j) || err != nil || len(secret) < 32 || sourceDeliveryDestinationKey(cfg) != j.lifecycle.native.destination {
		return trackedWooCrosswalkSeal{}, false
	}
	state := j.state
	record := state.Seen[code]
	if record == nil || record.Delivery == nil || record.TrackedHead == nil || record.TrackedCatalog == nil ||
		record.TrackedQueued != nil || (state.TrackedPending != nil && state.TrackedPending.Revision.Code == code) {
		return trackedWooCrosswalkSeal{}, false
	}
	head, binding := record.TrackedHead, record.TrackedCatalog
	current, ok := trackedCatalogCandidate(state, code, record)
	if !ok || state.NativeHead == nil || current != head.catalogCapture() || current != binding.sourceTrackedCatalogCapture ||
		binding.AppliedObservedAt == "" || !binding.valid() || head.Cursor > state.Stream.Acked ||
		state.NativeHead.Input.EventID != binding.CatalogEventID || state.NativeHead.Input.GeneratedAt != binding.CatalogAt ||
		!state.NativeHead.Input.Source.SameIdentity(canonical.Source{ID: state.SourceID, Dataset: state.Dataset, Revision: binding.CatalogRevision}) {
		return trackedWooCrosswalkSeal{}, false
	}
	payload := trackedWooCrosswalkPayload{
		Schema: trackedWooCrosswalkSchema, Namespace: j.lifecycle.native.namespace,
		Parent: sourceTrackedProductParent{record.EventID, record.Delivery.EventSHA256},
		Update: trackedWooCrosswalkUpdate{head.EventID, head.EventSHA, head.SourceRevision, head.RecordHash},
		Source: trackedWooCrosswalkSource{state.SourceID, state.Dataset, code}, Capture: current,
		Catalog: trackedWooCrosswalkCatalog{binding.CatalogEventID, binding.CatalogRevision, binding.CatalogAt},
		WireSHA: binding.WireSHA, RowHash: binding.RecordHash,
		Receipt: sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied,
			EventID: binding.CatalogEventID, GeneratedAt: binding.CatalogAt,
			Source: canonical.Source{ID: state.SourceID, Dataset: state.Dataset, Revision: binding.CatalogRevision}, ObservedAt: binding.AppliedObservedAt},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return trackedWooCrosswalkSeal{}, false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(trackedWooAdmissionSchema + "\x00"))
	_, _ = mac.Write(raw)
	return trackedWooCrosswalkSeal{trackedWooAdmissionSchema, raw, hex.EncodeToString(mac.Sum(nil))}, true
}
