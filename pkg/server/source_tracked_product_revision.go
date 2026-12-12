package server

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const sourceTrackedProductRevisionSchema = "patris.product-updated.edit-only.v1"

type sourceTrackedProductParent struct {
	EventID  string `json:"event_id"`
	EventSHA string `json:"event_sha256"`
}

type sourceTrackedProductRevisionHead struct {
	Revision       uint64 `json:"revision,string"`
	FactsSHA       string `json:"facts_sha256"`
	GeneratedAt    string `json:"generated_at"`
	SourceRevision string `json:"source_revision"`
	RecordHash     string `json:"record_hash"`
}

type sourceTrackedProductRevision struct {
	Schema     string                           `json:"schema"`
	Type       string                           `json:"type"`
	Intent     string                           `json:"intent"`
	EventID    string                           `json:"event_id"`
	SourceID   string                           `json:"source_id"`
	Dataset    string                           `json:"dataset"`
	Code       string                           `json:"product_code"`
	Parent     sourceTrackedProductParent       `json:"parent_creation"`
	Previous   sourceTrackedProductRevisionHead `json:"previous"`
	Current    sourceTrackedProductRevisionHead `json:"current"`
	Capture    sourceCreationLinkCapture        `json:"capture"`
	RecordHash string                           `json:"record_hash"`
	// Hash the unescaped UTF-8 bytes of this exact compact string. The
	// receiver does not have to recreate Go JSON object/member order.
	FactsJSON string `json:"facts_json"`
}

type sourceTrackedProductTransportPrevious struct {
	SourceRevision string `json:"source_revision"`
	RecordHash     string `json:"record_hash"`
}

type sourceTrackedProductUpdateFrame struct {
	Schema     string                                `json:"schema"`
	Type       string                                `json:"type"`
	Cursor     uint64                                `json:"cursor,string"`
	Original   sourceLifecycleRequest                `json:"original"`
	Parent     sourceTrackedProductParent            `json:"parent_creation"`
	Previous   sourceTrackedProductTransportPrevious `json:"previous"`
	Capture    sourceCreationLinkCapture             `json:"capture"`
	RecordHash string                                `json:"record_hash"`
	Product    json.RawMessage                       `json:"product"`
}

// Compose a testable update frame without wiring it to the deployed stream.
// The caller must supply a durably reserved stream cursor before transport.
func sourceTrackedProductUpdateFrameBytes(cursor uint64, revision *sourceTrackedProductRevision) ([]byte, error) {
	if cursor == 0 || revision == nil || !validDiscoveryDigest("sha256:"+revision.EventID) || !json.Valid([]byte(revision.FactsJSON)) ||
		revision.Schema != sourceTrackedProductRevisionSchema || revision.Type != "product.updated" || revision.Intent != "edit_only" ||
		!validDiscoveryDigest("sha256:"+revision.Parent.EventID) || !validDiscoveryDigest("sha256:"+revision.Parent.EventSHA) ||
		!validDiscoveryDigest(revision.Previous.SourceRevision) || !validDiscoveryDigest(revision.Previous.RecordHash) ||
		revision.Previous.Revision == ^uint64(0) || revision.Current.Revision != revision.Previous.Revision+1 ||
		revision.Current.SourceRevision != revision.Capture.SourceRevision || revision.Current.RecordHash != revision.RecordHash ||
		revision.Current.GeneratedAt != revision.Capture.GeneratedAt || revision.Current.FactsSHA != "sha256:"+lifecycleHash([]byte(revision.FactsJSON)) {
		return nil, errSourceProductLifecycleScope
	}
	unsigned := *revision
	unsigned.EventID = ""
	canonicalID, err := json.Marshal(unsigned)
	if err != nil || revision.EventID != lifecycleHash(canonicalID) {
		return nil, errSourceProductLifecycleScope
	}
	original, err := json.Marshal(revision)
	if err != nil || len(original) > lifecycleMaxEventBytes {
		return nil, errSourceProductLifecycleScope
	}
	return json.Marshal(sourceTrackedProductUpdateFrame{
		Schema: sourceCreationStreamSchema, Type: "update", Cursor: cursor,
		Original: sourceLifecycleRequest{Schema: lifecycleAdmissionSchema, EventID: revision.EventID, EventSHA256: lifecycleHash(original), EventBytes: original},
		Parent:   revision.Parent, Previous: sourceTrackedProductTransportPrevious{revision.Previous.SourceRevision, revision.Previous.RecordHash},
		Capture: revision.Capture, RecordHash: revision.RecordHash, Product: json.RawMessage(revision.FactsJSON),
	})
}

// Only the six already supported Patris facts are eligible. No warehouse
// balance, sale fields or inferred Woo availability leave the Patris source.
func sourceTrackedProductFacts(row *canonical.Product, category *canonical.Category) (string, bool) {
	if row == nil {
		return "", false
	}
	pub, ok := decodeSourceCreationPublicFacts(captureSourceCreationPublicFacts(row))
	if !ok {
		return "", false
	}
	witness := &sourceCreationWitness{}
	witness.sealStreamStaffFacts(row, category)
	var extra sourceCreationStaffFacts
	if witness.StaffFactsJSON != "" && json.Unmarshal([]byte(witness.StaffFactsJSON), &extra) != nil {
		return "", false
	}
	raw, err := json.Marshal(sourceCreationStreamProduct{sourceCreationPublicFacts: *pub, CategoryCode: extra.CategoryCode, CategoryName: extra.CategoryName, Serial: extra.Serial})
	return string(raw), err == nil
}

func sourceTrackedProductFirstHead(code string, original *sourceProductCreation) (sourceTrackedProductRevisionHead, error) {
	var frame sourceCreationStreamFrame
	bytes, err := sourceCreationFrameBytes(code, original)
	if err != nil || json.Unmarshal(bytes, &frame) != nil || frame.Product == nil {
		return sourceTrackedProductRevisionHead{}, errSourceProductLifecycleScope
	}
	facts, err := json.Marshal(frame.Product)
	if err != nil {
		return sourceTrackedProductRevisionHead{}, err
	}
	return sourceTrackedProductRevisionHead{FactsSHA: "sha256:" + lifecycleHash(facts), GeneratedAt: original.Witness.GeneratedAt,
		SourceRevision: original.SourceRevision, RecordHash: original.Witness.RecordHash}, nil
}

// prepareSourceTrackedProductRevision is a staged, default-OFF producer
// boundary. It cannot append to the current creation journal, reserve a
// transport envelope, or affect a provider. The enablement and last committed
// revision must come from the future durably tracked subscriber lane, not
// from arbitrary inbound requests or the current Woo product inventory.
func prepareSourceTrackedProductRevision(enabled bool, state sourceProductCreationsState, code string, prior *sourceTrackedProductRevisionHead, snapshot *canonical.Envelope) (*sourceTrackedProductRevision, error) {
	if !enabled || state.Stream == nil || !state.Stream.TelegramGranted {
		return nil, nil
	}
	original := state.Seen[code]
	if original == nil {
		return nil, nil
	} // baseline/excluded/never-captured: no edit and no new notice
	if original.StreamSequence == 0 || original.StreamSequence > state.Stream.Acked {
		return nil, nil
	}
	if original.Delivery == nil || original.Witness == nil || original.EventID != sourceProductCreationID(state.SourceID, state.Dataset, code) ||
		!validDiscoveryDigest("sha256:"+original.Delivery.EventSHA256) || lifecycleHash(original.Delivery.EventBytes) != original.Delivery.EventSHA256 ||
		snapshot == nil || snapshot.Source.ID != state.SourceID || snapshot.Source.Dataset != state.Dataset || snapshot.InputMode != canonical.InputModePatrisInputs ||
		canonical.ValidateEnvelopeIdentity(snapshot) != nil {
		return nil, errSourceProductLifecycleScope
	}
	if slices.Contains(snapshot.QuarantinedCodes, code) || slices.Contains(snapshot.ExcludedCodes, code) {
		return nil, nil
	}
	var row *canonical.Product
	for i := range snapshot.Products {
		if snapshot.Products[i].ProductCode == code {
			row = &snapshot.Products[i]
			break
		}
	}
	if row == nil {
		return nil, nil
	} // no fabricated deletion or stock state
	cats := indexFirstCaptureCategories(snapshot.Categories)
	facts, ok := sourceTrackedProductFacts(row, cats[row.CategoryCode])
	if !ok {
		return nil, errSourceProductLifecycleScope
	}
	observation := sourceTrackedObservation{
		SnapshotID: snapshot.EventID, SourceRevision: snapshot.Source.Revision, GeneratedAt: snapshot.GeneratedAt,
		RecordHash: row.RecordHash, FactsJSON: facts, ObservedAt: snapshot.GeneratedAt,
	}
	return trackedRevisionFromObservation(state, code, prior, observation)
}

func trackedRevisionFromObservation(state sourceProductCreationsState, code string, prior *sourceTrackedProductRevisionHead, observation sourceTrackedObservation) (*sourceTrackedProductRevision, error) {
	original := state.Seen[code]
	if original == nil || original.Delivery == nil || original.Witness == nil || !observation.valid() {
		return nil, errSourceProductLifecycleScope
	}
	first, err := sourceTrackedProductFirstHead(code, original)
	if err != nil {
		return nil, err
	}
	head := first
	if prior != nil {
		if prior.Revision == 0 && *prior != first {
			return nil, errSourceProductLifecycleScope
		}
		head = *prior
	}
	at, e1 := time.Parse(time.RFC3339Nano, observation.GeneratedAt)
	before, e2 := time.Parse(time.RFC3339Nano, head.GeneratedAt)
	firstAt, e3 := time.Parse(time.RFC3339Nano, first.GeneratedAt)
	if e1 != nil || e2 != nil || e3 != nil || before.Before(firstAt) || !validDiscoveryDigest(head.FactsSHA) ||
		!validDiscoveryDigest(head.SourceRevision) || !validDiscoveryDigest(head.RecordHash) || head.Revision == ^uint64(0) {
		return nil, errSourceProductLifecycleScope
	}
	if !at.After(before) {
		return nil, nil
	}
	sha := observation.factsSHA()
	if sha == head.FactsSHA && observation.RecordHash == head.RecordHash {
		return nil, nil
	}
	event := &sourceTrackedProductRevision{
		Schema: sourceTrackedProductRevisionSchema, Type: "product.updated", Intent: "edit_only", SourceID: state.SourceID, Dataset: state.Dataset, Code: code,
		Parent:   sourceTrackedProductParent{original.EventID, original.Delivery.EventSHA256},
		Previous: head, Current: sourceTrackedProductRevisionHead{head.Revision + 1, sha, observation.GeneratedAt, observation.SourceRevision, observation.RecordHash},
		Capture:    sourceCreationLinkCapture{SnapshotID: observation.SnapshotID, SourceRevision: observation.SourceRevision, GeneratedAt: observation.GeneratedAt},
		RecordHash: observation.RecordHash, FactsJSON: observation.FactsJSON,
	}
	// ID hashes these exact compact JSON bytes with the event ID member empty.
	// The cached original creation bytes and message ID remain untouched.
	clean, err := json.Marshal(event)
	if err != nil || len(clean) > 8192 {
		return nil, errSourceProductLifecycleScope
	}
	event.EventID = lifecycleHash(clean)
	return event, nil
}
