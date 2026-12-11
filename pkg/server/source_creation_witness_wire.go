package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const (
	sourceCreationWitnessSchema        = "digitalogic.patris-creation-witness.v1"
	sourceCreationWitnessReceiptSchema = "digitalogic.patris-creation-witness-receipt.v1"
	sourceCreationWitnessMaxBody       = 32 << 10
)

type sourceCreationWitnessIdentity struct {
	Schema  string           `json:"schema"`
	EventID string           `json:"event_id"`
	Source  canonical.Source `json:"source"`
}

type sourceCreationWitnessContent struct {
	Witness  sourceCreationLinkWitness  `json:"witness"`
	Original sourceLifecycleRequest     `json:"original"`
	Product  *sourceCreationPublicFacts `json:"product"`
}

type sourceCreationWitnessEnvelope struct {
	sourceCreationWitnessIdentity
	Payload sourceCreationWitnessContent `json:"creation_link_witness"`
}

type sourceCreationWitnessSelector struct {
	EventID                string `json:"event_id"`
	EventSHA256            string `json:"event_sha256"`
	CatalogInputBodySHA256 string `json:"catalog_input_body_sha256"`
	WitnessSHA256          string `json:"witness_sha256"`
}

type sourceCreationWitnessStatus struct {
	sourceDeliveryReceiptRequest
	Witness sourceCreationWitnessSelector `json:"creation_link_witness_status"`
}

type sourceCreationWitnessPacket struct {
	Body     []byte
	Status   []byte
	Selector sourceCreationWitnessSelector
}

// Prepare both witness packets from the locally anchored V4 data. The caller
// must durably reserve these exact bytes before transport; it cannot rederive
// them from a current row. This is native pre-write custody, not broker/Telegram
// admission or proof of a later Woo effect.
func prepareSourceCreationWitnessPacket(linked sourceCreationLinkAdmission) (sourceCreationWitnessPacket, error) {
	return encodeSourceCreationWitnessPacket(linked, false)
}

// Historical witness reservations retain their exact status selector bytes.
// The old admission encoding is used only to verify the existing digest:
// never return legacy admission bytes to a write caller.
func encodeSourceCreationWitnessPacket(linked sourceCreationLinkAdmission, legacyStatusOnly bool) (sourceCreationWitnessPacket, error) {
	i, w := linked.Item, linked.Witness
	original := i.Event
	if linked.Product == nil || !linked.Product.valid() || !validLifecycleText(w.SourceID) || !validLifecycleText(w.Dataset) ||
		!validLifecycleText(w.ProductCode) || w.ProductCode != i.ProductCode || w.RecordHash != i.RecordHash ||
		w.CaptureSnapshotID != i.Capture.SnapshotID || w.CaptureSourceRevision != i.Capture.SourceRevision || w.CaptureGeneratedAt != i.Capture.GeneratedAt ||
		original.Schema != lifecycleAdmissionSchema || w.EventID != original.EventID || w.EventSHA256 != original.EventSHA256 ||
		!validDiscoveryDigest("sha256:"+w.EventID) || !validDiscoveryDigest("sha256:"+w.EventSHA256) ||
		len(original.EventBytes) == 0 || len(original.EventBytes) > lifecycleMaxEventBytes || lifecycleHash(original.EventBytes) != w.EventSHA256 {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	for _, value := range []string{w.CatalogEventID, w.CatalogInputRevision, w.CatalogInputBodySHA256, w.RecordHash, w.CaptureSnapshotID, w.CaptureSourceRevision} {
		if !validDiscoveryDigest(value) {
			return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
		}
	}
	for _, value := range []string{w.CatalogGeneratedAt, w.CaptureGeneratedAt} {
		if _, err := time.Parse(time.RFC3339Nano, value); err != nil {
			return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
		}
	}
	var event sourceLifecycleEvent
	if json.Unmarshal(original.EventBytes, &event) != nil || event.Schema != lifecycleEventSchema || event.EventType != "product.created" ||
		event.Source != "patris_export" || event.EventID != w.EventID || event.EventID != sourceProductCreationID(w.SourceID, w.Dataset, w.ProductCode) ||
		event.SourceContext.ID != w.SourceID || event.SourceContext.Dataset != w.Dataset || event.Subject.Kind != "product" || event.Subject.ProductID != nil ||
		event.Subject.ProductCode != w.ProductCode || event.Cause.Kind != "genuine_create" || event.Data.CaptureSnapshotID != w.CaptureSnapshotID ||
		event.Data.SourceRevision != w.CaptureSourceRevision {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	source := canonical.Source{ID: w.SourceID, Dataset: w.Dataset, Revision: w.CatalogInputRevision}
	identity := sourceCreationWitnessIdentity{sourceCreationWitnessSchema, w.CatalogEventID, source}
	content := sourceCreationWitnessContent{Witness: w, Original: original}
	if linked.Product.Title != "" || linked.Product.Unit != "" || linked.Product.Weight != nil {
		content.Product = linked.Product
	}
	var envelope any = sourceCreationWitnessEnvelope{identity, content}
	if legacyStatusOnly {
		envelope = struct {
			sourceCreationWitnessIdentity
			Payload sourceCreationWitnessContent `json:"creation_link_witness_v1"`
		}{identity, content}
	}
	body, err := json.Marshal(envelope)
	if err != nil || len(body) > sourceCreationWitnessMaxBody {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	selector := sourceCreationWitnessSelector{w.EventID, w.EventSHA256, w.CatalogInputBodySHA256, "sha256:" + lifecycleHash(body)}
	request := sourceDeliveryReceiptRequest{EventID: w.CatalogEventID, GeneratedAt: w.CatalogGeneratedAt, Source: source}
	var statusRequest any = sourceCreationWitnessStatus{request, selector}
	if legacyStatusOnly {
		statusRequest = struct {
			sourceDeliveryReceiptRequest
			Witness sourceCreationWitnessSelector `json:"creation_link_witness_status_v1"`
		}{request, selector}
		body = nil
	}
	status, err := json.Marshal(statusRequest)
	if err != nil {
		return sourceCreationWitnessPacket{}, errSourceProductLifecycleScope
	}
	return sourceCreationWitnessPacket{Body: body, Status: status, Selector: selector}, nil
}

// No status failure ever proves absence, and no response is provider delivery.
func positiveSourceCreationWitnessReceipt(httpStatus int, raw []byte, namespace string, selector sourceCreationWitnessSelector, initialResponse bool) bool {
	if httpStatus != http.StatusOK || len(raw) > lifecycleMaxReceiptBytes || !validLifecycleText(namespace) || !wellFormedSourceCreationJournalStrings(raw) {
		return false
	}
	outer, ok := closedCreationLinkObject(raw, "success", "data")
	if !ok || !bytes.Equal(outer["success"], []byte("true")) {
		return false
	}
	data, ok := closedCreationLinkObject(outer["data"], "schema", "namespace", "event_id", "event_sha256", "catalog_input_body_sha256", "witness_sha256", "state")
	if !ok {
		return false
	}
	field := func(key string) string {
		var value string
		_ = json.Unmarshal(data[key], &value)
		return value
	}
	return field("schema") == sourceCreationWitnessReceiptSchema && field("namespace") == namespace && field("event_id") == selector.EventID &&
		field("event_sha256") == selector.EventSHA256 && field("catalog_input_body_sha256") == selector.CatalogInputBodySHA256 &&
		field("witness_sha256") == selector.WitnessSHA256 && (field("state") == "committed" || initialResponse && field("state") == "duplicate")
}
