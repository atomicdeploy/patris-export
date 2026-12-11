package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const (
	creationLinkReceiptMaxBytes = 72 << 10
	creationLinkOpaqueMaxBytes  = 64 << 10
)

type sourceCreationLinkReceiptItem struct {
	EventID     string                    `json:"event_id"`
	EventSHA256 string                    `json:"event_sha256"`
	ProductCode string                    `json:"product_code"`
	RecordHash  string                    `json:"record_hash"`
	Capture     sourceCreationLinkCapture `json:"capture"`
	State       string                    `json:"state"`
	Effect      string                    `json:"effect"`
	ProductID   string                    `json:"product_id"`
	MarkerID    string                    `json:"marker_id"`
}

type sourceCreationLinkReceipt struct {
	Schema                 string                          `json:"schema"`
	Namespace              string                          `json:"namespace"`
	FrameSHA256            string                          `json:"frame_sha256"`
	CatalogInputBodySHA256 string                          `json:"catalog_input_body_sha256"`
	SenderCoverageSHA256   string                          `json:"sender_coverage_sha256"`
	ReceiverFloorSHA256    string                          `json:"receiver_floor_sha256"`
	Catalog                creationLinkCatalogTuple        `json:"catalog"`
	Coverage               creationLinkCatalogCoverage     `json:"coverage"`
	Items                  []sourceCreationLinkReceiptItem `json:"items"`
}

// sourceCreationLinkWitness is the closed projection expected by the native
// receiver's protected first-capture reader. This is not caller-supplied
// authority, a provider credential, a receiver-floor decision or a Woo receipt.
type sourceCreationLinkWitness struct {
	SourceID               string `json:"source_id"`
	Dataset                string `json:"dataset"`
	EventID                string `json:"event_id"`
	EventSHA256            string `json:"event_sha256"`
	ProductCode            string `json:"product_code"`
	CatalogEventID         string `json:"catalog_event_id"`
	CatalogInputRevision   string `json:"catalog_input_revision"`
	CatalogGeneratedAt     string `json:"catalog_generated_at"`
	RecordHash             string `json:"record_hash"`
	CatalogInputBodySHA256 string `json:"catalog_input_body_sha256"`
	CaptureSnapshotID      string `json:"capture_snapshot_id"`
	CaptureSourceRevision  string `json:"capture_source_revision"`
	CaptureGeneratedAt     string `json:"capture_generated_at"`
}

// readCreationLinkWitness is local-only. A future enrolled issuer must choose
// the binding scope, then authenticate and authorize the holder of this result
// separately. The exact Code lookup never borrows a current row, a later slot,
// or a legacy unseen/unanchored event. No catalog records or facts are exposed.
func (outbox *sourceDeliveryOutbox) readCreationLinkWitness(scope, sourceID, dataset, code, eventID string) (sourceCreationLinkWitness, bool) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	return outbox.productCreations.creationLinkWitness(scope, sourceID, dataset, code, eventID, sourceDeliveryDestinationKey(outbox.server.Config()))
}

func (j *sourceProductCreations) creationLinkWitness(scope, sourceID, dataset, code, eventID, destinationKey string) (sourceCreationLinkWitness, bool) {
	if j == nil || j.state.Schema != sourceProductCreationLinkSchema || !validLifecycleText(scope) || j.state.LifecycleScope != scope ||
		j.state.SourceID != sourceID || j.state.Dataset != dataset || destinationKey == "" {
		return sourceCreationLinkWitness{}, false
	}
	record := j.state.Seen[code]
	if record == nil || record.Delivery == nil || !record.Witness.valid() || record.Witness.PublicFactsJSON == "" ||
		record.CatalogAnchor == "" || record.EventID != eventID {
		return sourceCreationLinkWitness{}, false
	}
	anchor := j.state.CatalogAnchors[record.CatalogAnchor]
	selector, exact := anchor.selector()
	if !exact || selector.Source.ID != sourceID || selector.Source.Dataset != dataset || anchor.DestinationKey != destinationKey ||
		selector.CatalogInputBodySHA256 != record.CatalogAnchor {
		return sourceCreationLinkWitness{}, false
	}
	return creationLinkWitnessForRecord(selector, code, record), true
}

func creationLinkWitnessForRecord(selector creationLinkCatalogSelector, code string, record *sourceProductCreation) sourceCreationLinkWitness {
	return sourceCreationLinkWitness{
		SourceID: selector.Source.ID, Dataset: selector.Source.Dataset, EventID: record.EventID, EventSHA256: record.Delivery.EventSHA256, ProductCode: code,
		CatalogEventID: selector.EventID, CatalogInputRevision: selector.Source.Revision, CatalogGeneratedAt: selector.GeneratedAt,
		RecordHash: record.Witness.RecordHash, CatalogInputBodySHA256: record.CatalogAnchor,
		CaptureSnapshotID: record.SnapshotEventID, CaptureSourceRevision: record.SourceRevision, CaptureGeneratedAt: record.Witness.GeneratedAt,
	}
}

// probeSourceCreationLinkReceipt is the protected, read-only status check for
// an explicitly enrolled receiver and a locally retained first anchor. The
// namespace must come from the binding, never from the packet. Its independently
// computed floor digest is read from the authenticated native status, not
// reconstructed from the sender bitmap. This path has no absence or retry
// result and is not started by the ordinary catalog runner.
func probeSourceCreationLinkReceipt(ctx context.Context, cfg appconfig.Config, namespace string, anchor sourceCreationLinkAnchor) (sourceCreationLinkReceipt, error) {
	selector, exact := anchor.selector()
	if !exact || !cfg.SendUpdates.CaptureProductCreations || !validLifecycleText(namespace) || selector.Source.ID != cfg.Canonical.SourceID ||
		anchor.DestinationKey == "" || anchor.DestinationKey != sourceDeliveryDestinationKey(cfg) {
		return sourceCreationLinkReceipt{}, errSourceDeliveryReceiptProbe
	}
	if _, ok := anchor.frame(selector); !ok {
		return sourceCreationLinkReceipt{}, errSourceDeliveryReceiptProbe
	}
	body, status, err := postSourceDeliveryReceipt(ctx, cfg, []byte(anchor.StatusSelectorJSON), creationLinkReceiptMaxBytes)
	if err != nil {
		return sourceCreationLinkReceipt{}, errSourceDeliveryReceiptProbe
	}
	return decodeSourceCreationLinkReceipt(status, body, namespace, anchor)
}

func decodeSourceCreationLinkReceipt(status int, body []byte, namespace string, anchor sourceCreationLinkAnchor) (sourceCreationLinkReceipt, error) {
	unknown := errSourceDeliveryReceiptProbe
	if status != http.StatusOK || len(body) > creationLinkReceiptMaxBytes || !validLifecycleText(namespace) || !wellFormedSourceCreationJournalStrings(body) {
		return sourceCreationLinkReceipt{}, unknown
	}
	selector, exact := anchor.selector()
	frame, anchored := anchor.frame(selector)
	var wrapper creationLinkCatalogWrapper
	if !exact || !anchored || json.Unmarshal([]byte(selector.opaque()), &wrapper) != nil {
		return sourceCreationLinkReceipt{}, unknown
	}
	outer, ok := closedCreationLinkObject(body, "success", "data")
	if !ok || !bytes.Equal(outer["success"], []byte("true")) {
		return sourceCreationLinkReceipt{}, unknown
	}
	receiptMember := "creation_link_receipt"
	if selector.legacy() {
		receiptMember = "creation_link_receipt_v1"
	}
	data, ok := closedCreationLinkObject(outer["data"], "schema", "status", "event_id", "generated_at", "source",
		"pending_products", "deferred_products", "observed_at", receiptMember)
	if !ok || !bytes.Equal(data["pending_products"], []byte("0")) || !bytes.Equal(data["deferred_products"], []byte("0")) {
		return sourceCreationLinkReceipt{}, unknown
	}
	if _, ok := closedCreationLinkObject(data["source"], "id", "dataset", "revision"); !ok {
		return sourceCreationLinkReceipt{}, unknown
	}
	var response sourceDeliveryReceiptProbe
	var opaque string
	if json.Unmarshal(outer["data"], &response) != nil || response.Status != sourceDeliveryReceiptApplied ||
		json.Unmarshal(data[receiptMember], &opaque) != nil ||
		validateSourceDeliveryReceiptProbe(response, &canonical.Envelope{
			EventID: selector.EventID, GeneratedAt: selector.GeneratedAt, Source: selector.Source,
		}) != nil || len(opaque) > creationLinkOpaqueMaxBytes {
		return sourceCreationLinkReceipt{}, unknown
	}
	quoted, _ := json.Marshal(opaque)
	if len(quoted) > creationLinkOpaqueMaxBytes {
		return sourceCreationLinkReceipt{}, unknown
	}
	var receipt sourceCreationLinkReceipt
	if json.Unmarshal([]byte(opaque), &receipt) != nil {
		return sourceCreationLinkReceipt{}, unknown
	}
	// The native receiver emits the compact Go-compatible inner JSON. Exact
	// re-encoding rejects duplicate, case-aliased, null and unknown members.
	compact, _ := json.Marshal(receipt)
	if string(compact) != opaque || receipt.Schema != "digitalogic.product-creation-link-receipt.v1" ||
		receipt.Namespace != namespace || receipt.FrameSHA256 != wrapper.FrameSHA256 || receipt.CatalogInputBodySHA256 != selector.CatalogInputBodySHA256 ||
		receipt.SenderCoverageSHA256 != anchor.SenderCoverageSHA256 || !validDiscoveryDigest(receipt.ReceiverFloorSHA256) ||
		receipt.Catalog != frame.Catalog || receipt.Coverage != frame.Coverage || len(receipt.Items) != len(frame.Items) {
		return sourceCreationLinkReceipt{}, unknown
	}
	markers := make(map[string]bool, len(receipt.Items))
	products := make(map[string]bool, len(receipt.Items))
	for i, item := range receipt.Items {
		original := frame.Items[i]
		if item.State != "committed" || item.EventID != original.Event.EventID || item.EventSHA256 != original.Event.EventSHA256 ||
			item.ProductCode != original.ProductCode || item.RecordHash != original.RecordHash || item.Capture != original.Capture ||
			(item.Effect != "created_new_woo_product" && item.Effect != "linked_existing_woo_product") ||
			!validDiscoveryDigest("sha256:"+item.MarkerID) || !validCreationLinkWooID(item.ProductID) || markers[item.MarkerID] || products[item.ProductID] {
			return sourceCreationLinkReceipt{}, unknown
		}
		markers[item.MarkerID], products[item.ProductID] = true, true
	}
	return receipt, nil
}

func validCreationLinkWooID(id string) bool {
	if len(id) == 0 || len(id) > 19 || id[0] == '0' {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Check exact keys without requiring the server's outer whitespace or field
// order. The JSON string inside the selected receipt member remains byte-exact.
func closedCreationLinkObject(raw []byte, keys ...string) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if v, err := d.Token(); err != nil || v != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(keys))
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || len(fields) >= len(keys) || fields[name] != nil {
			return nil, false
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, false
		}
		fields[name] = value
	}
	if _, err := d.Token(); err != nil || d.Decode(new(any)) != io.EOF || len(fields) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return nil, false
		}
	}
	return fields, true
}
