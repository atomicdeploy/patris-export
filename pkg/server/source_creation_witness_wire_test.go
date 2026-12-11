package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
)

func TestCreationLinkFactsCaptureOnlyRealAllowlistedSourceValues(t *testing.T) {
	weight, _ := pricingcatalog.NewDecimal("3.400")
	internalPrice, _ := pricingcatalog.NewDecimal("985.2")
	row := &canonical.Product{
		Name: "برد & آداپتور", Unit: "عدد", WeightGrams: weight,
		WarehouseStock: map[string]float64{"private-location": 50}, ForeignPrice: internalPrice, PriceSourceAmount: internalPrice,
		Serial: "private-serial", Location: "private-location",
	}
	raw := captureSourceCreationPublicFacts(row)
	verified, valid := decodeSourceCreationPublicFacts(raw)
	if !valid || verified.Title != row.Name || verified.Unit != row.Unit || verified.Weight == nil || verified.Weight.Value != "3.4" || verified.Weight.Unit != "g" ||
		strings.Contains(raw, "985") || strings.Contains(raw, "private") || strings.Contains(raw, "stock") || strings.Contains(raw, "price") {
		t.Fatal("first-capture projection either lost approved facts or exposed private source inputs")
	}
	row.Name, row.Unit, row.WeightGrams = "<strong>not plain</strong>", strings.Repeat("ا", 65), nil
	if raw := captureSourceCreationPublicFacts(row); raw != `{}` {
		t.Fatal("unknown, markup, and over-limit values must be omitted")
	}
	for _, raw := range []string{`{"title":"first","title":"second"}`, `{"title":"first","stock":200}`, `{"title":"\uD800"}`, `{"weight":{"value":"1.0","unit":"kg"}}`} {
		if _, ok := decodeSourceCreationPublicFacts(raw); ok {
			t.Fatalf("unsafe local durable product projection accepted: %s", raw)
		}
	}
}

func TestCreationLinkIssuerPacketBindsOriginalCatalogWitnessAndStatus(t *testing.T) {
	var packet sourceCreationWitnessPacket
	var captured sourceCreationLinkAdmission
	binding := &sourceLifecycleBinding{scope: "fixture-wp", creationLink: func(_ context.Context, op sourceLifecycleOperation, raw []byte, linked sourceCreationLinkAdmission) (sourceLifecycleReply, error) {
		if op != lifecycleAdmit {
			t.Fatal("unexpected status call")
		}
		captured = linked
		var err error
		packet, err = prepareSourceCreationWitnessPacket(linked)
		if err != nil {
			t.Fatal(err)
		}
		return fixtureLifecycleReceipt(t, op, raw, "not_required"), nil
	}}
	o, _ := lifecycleFixture(t, binding)
	prepared := fixtureReserveCreationLink(t, o)
	runLifecycleOnce(t, o, true)
	body, ok := closedCreationLinkObject(packet.Body, "schema", "event_id", "source", "creation_link_witness")
	if !ok || !bytes.Equal(body["schema"], []byte(`"digitalogic.patris-creation-witness.v1"`)) ||
		packet.Selector.CatalogInputBodySHA256 != prepared.Selector.CatalogInputBodySHA256 || packet.Selector.WitnessSHA256 != "sha256:"+lifecycleHash(packet.Body) {
		t.Fatal("witness admission did not bind the exact raw body and selected catalog")
	}
	payload, ok := closedCreationLinkObject(body["creation_link_witness"], "witness", "original", "product")
	var projection map[string]json.RawMessage
	if !ok || json.Unmarshal(payload["witness"], &projection) != nil || len(projection) != 13 || !bytes.Equal(payload["product"], []byte("null")) {
		t.Fatal("incorrect thirteen-field witness or unverified initial product data")
	}
	var status sourceCreationWitnessStatus
	_, currentStatus := closedCreationLinkObject(packet.Status, "event_id", "generated_at", "source", "creation_link_witness_status")
	if !currentStatus || json.Unmarshal(packet.Status, &status) != nil || status.EventID != prepared.Selector.EventID || status.GeneratedAt != prepared.Selector.GeneratedAt ||
		!status.Source.SameIdentity(prepared.Selector.Source) || status.Witness != packet.Selector {
		t.Fatal("status selector did not preserve the exact body, identity and original hashes")
	}
	receipt := func(state string, selection sourceCreationWitnessSelector) []byte {
		b, _ := json.Marshal(map[string]any{"success": true, "data": map[string]any{
			"schema": sourceCreationWitnessReceiptSchema, "namespace": "fixture_wp_", "event_id": selection.EventID,
			"event_sha256": selection.EventSHA256, "catalog_input_body_sha256": selection.CatalogInputBodySHA256, "witness_sha256": selection.WitnessSHA256,
			"state": state,
		}})
		return b
	}
	if !positiveSourceCreationWitnessReceipt(http.StatusOK, receipt("committed", packet.Selector), "fixture_wp_", packet.Selector, false) ||
		!positiveSourceCreationWitnessReceipt(http.StatusOK, receipt("duplicate", packet.Selector), "fixture_wp_", packet.Selector, true) ||
		positiveSourceCreationWitnessReceipt(http.StatusOK, receipt("duplicate", packet.Selector), "fixture_wp_", packet.Selector, false) ||
		positiveSourceCreationWitnessReceipt(http.StatusNotFound, receipt("committed", packet.Selector), "fixture_wp_", packet.Selector, false) ||
		positiveSourceCreationWitnessReceipt(http.StatusOK, receipt("committed", packet.Selector), "wrong_wp_", packet.Selector, false) {
		t.Fatal("unknown, wrong scope, or read-only duplicate incorrectly proved custody")
	}
	bad := packet.Selector
	bad.WitnessSHA256 = "sha256:" + lifecycleHash(packet.Status)
	if positiveSourceCreationWitnessReceipt(http.StatusOK, receipt("committed", bad), "fixture_wp_", packet.Selector, false) {
		t.Fatal("hash of the status request was accepted instead of the original witness body")
	}
	legacy, err := encodeSourceCreationWitnessPacket(captured, true)
	retainedBody := bytes.Replace(packet.Body, []byte(`"creation_link_witness":`), []byte(`"creation_link_witness_v1":`), 1)
	retainedStatus := bytes.Replace(packet.Status, []byte(`"creation_link_witness_status":`), []byte(`"creation_link_witness_status_v1":`), 1)
	historicalDigest := "sha256:" + lifecycleHash(retainedBody)
	retainedStatus = bytes.Replace(retainedStatus, []byte(packet.Selector.WitnessSHA256), []byte(historicalDigest), 1)
	if err != nil || len(legacy.Body) != 0 || !bytes.Equal(legacy.Status, retainedStatus) || legacy.Selector.WitnessSHA256 != historicalDigest {
		t.Fatal("historical witness verification changed status bytes or exposed an admission body")
	}
	captured.Witness.CaptureSnapshotID = "sha256:" + strings.Repeat("3", 64)
	if _, err := prepareSourceCreationWitnessPacket(captured); err == nil {
		t.Fatal("a replacement catalog identity was accepted as the first capture")
	}
}
