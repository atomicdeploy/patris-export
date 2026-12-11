package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const fixtureCreationLinkReceiver = "dgl_creation_"

func fixtureCreationLinkStatus(t *testing.T) (sourceCreationLinkAnchor, sourceCreationLinkReceipt, appconfig.Config) {
	t.Helper()
	o, _ := fixtureCreationLinkCatalog(t)
	o.mu.Lock()
	baseline := *o.state.Active
	_, err := o.completeActiveLocked(baseline, sourceDeliveryEntryContract(&baseline).Source)
	o.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := o.reserveCreationLinkCatalog()
	if err != nil {
		t.Fatal(err)
	}
	anchor := o.productCreations.state.CatalogAnchors[prepared.Selector.CatalogInputBodySHA256]
	frame := fixtureCreationLinkFrame(t, prepared)
	item := frame.Items[0]
	var w creationLinkCatalogWrapper
	if err := json.Unmarshal([]byte(prepared.Selector.CreationLink), &w); err != nil {
		t.Fatal(err)
	}
	return anchor, sourceCreationLinkReceipt{
		Schema: "digitalogic.product-creation-link-receipt.v1", Namespace: fixtureCreationLinkReceiver, FrameSHA256: w.FrameSHA256,
		CatalogInputBodySHA256: prepared.Selector.CatalogInputBodySHA256, SenderCoverageSHA256: anchor.SenderCoverageSHA256,
		ReceiverFloorSHA256: "sha256:" + strings.Repeat("d", 64), Catalog: frame.Catalog, Coverage: frame.Coverage,
		Items: []sourceCreationLinkReceiptItem{{EventID: item.Event.EventID, EventSHA256: item.Event.EventSHA256, ProductCode: item.ProductCode,
			RecordHash: item.RecordHash, Capture: item.Capture, State: "committed", Effect: "created_new_woo_product", ProductID: "42", MarkerID: strings.Repeat("b", 64)}},
	}, o.server.Config()
}

func fixtureCreationLinkStatusBody(t *testing.T, anchor sourceCreationLinkAnchor, raw string) []byte {
	t.Helper()
	selector, ok := anchor.selector()
	if !ok {
		t.Fatal("invalid fixture selector")
	}
	encoded, err := json.MarshalIndent(struct {
		Success bool `json:"success"`
		Data    struct {
			sourceDeliveryReceiptProbe
			Opaque string `json:"creation_link_receipt"`
		} `json:"data"`
	}{Success: true, Data: struct {
		sourceDeliveryReceiptProbe
		Opaque string `json:"creation_link_receipt"`
	}{sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied, EventID: selector.EventID,
		GeneratedAt: selector.GeneratedAt, Source: selector.Source, ObservedAt: "2026-12-11T12:00:00+00:00"}, raw}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestCreationLinkReceiptUsesAuthenticatedExactStatusSelector(t *testing.T) {
	anchor, expected, cfg := fixtureCreationLinkStatus(t)
	t.Setenv(sourceDeliveryOutboxTestSecretEnv, "fixture-source-credential")
	opaque, _ := json.Marshal(expected)
	answer := fixtureCreationLinkStatusBody(t, anchor, string(opaque))
	var requests atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != anchor.StatusSelectorJSON || r.Method != http.MethodPost || r.URL.Path != "/wp-json/digitalogic/patris/product-sync/receipt" ||
			r.Header.Get(updateout.ProductSyncSecretHeader) != "fixture-source-credential" {
			t.Error("typed probe sent the wrong route, credential scope, or exact frozen selector")
		}
		_, _ = w.Write(answer)
	}))
	defer receiver.Close()
	cfg.SendUpdates.URL = receiver.URL + "/wp-json/digitalogic/patris/product-sync"
	if _, err := probeSourceCreationLinkReceipt(context.Background(), cfg, expected.Namespace, anchor); err == nil || requests.Load() != 0 {
		t.Fatal("an anchor reserved for another destination escaped to the new route")
	}
	// This local fixture is now explicitly enrolled to the ephemeral endpoint.
	anchor.DestinationKey = sourceDeliveryDestinationKey(cfg)
	actual, err := probeSourceCreationLinkReceipt(context.Background(), cfg, expected.Namespace, anchor)
	if err != nil || actual.CatalogInputBodySHA256 != expected.CatalogInputBodySHA256 || actual.ReceiverFloorSHA256 != expected.ReceiverFloorSHA256 ||
		len(actual.Items) != 1 || actual.Items[0] != expected.Items[0] || requests.Load() != 1 {
		t.Fatalf("typed native status failed: %v", err)
	}
	cfg.SendUpdates.CaptureProductCreations = false
	if _, err := probeSourceCreationLinkReceipt(context.Background(), cfg, expected.Namespace, anchor); err == nil || requests.Load() != 1 {
		t.Fatal("disabled local lane sent a typed receipt request")
	}
}

func TestCreationLinkReceiptSelectsHistoricalSpellingOnlyForExactHistoricalSelector(t *testing.T) {
	current, expected, _ := fixtureCreationLinkStatus(t)
	historical := current
	historical.StatusSelectorJSON = strings.Replace(current.StatusSelectorJSON, `"creation_link":`, `"creation_link_v1":`, 1)
	selector, ok := historical.selector()
	if !ok || !selector.legacy() || selector.CreationLink != "" {
		t.Fatal("exact retained status bytes were not recognized as historical")
	}
	reencoded, err := selector.marshalStatus()
	if err != nil || string(reencoded) != historical.StatusSelectorJSON {
		t.Fatal("historical selector was normalized or rewritten")
	}
	mixed := historical
	canonicalMember, _ := json.Marshal(selector.opaque())
	mixed.StatusSelectorJSON = strings.Replace(mixed.StatusSelectorJSON, `"creation_link_v1":`, `"creation_link":`+string(canonicalMember)+`,"creation_link_v1":`, 1)
	if _, ok := mixed.selector(); ok {
		t.Fatal("ambiguous selector aliases were accepted")
	}
	opaque, _ := json.Marshal(expected)
	now := fixtureCreationLinkStatusBody(t, current, string(opaque))
	old := bytes.Replace(now, []byte(`"creation_link_receipt":`), []byte(`"creation_link_receipt_v1":`), 1)
	mixedReply := bytes.Replace(now, []byte(`"creation_link_receipt":`), []byte(`"creation_link_receipt_v1":null,"creation_link_receipt":`), 1)
	for _, trial := range []struct {
		anchor sourceCreationLinkAnchor
		body   []byte
		want   bool
	}{
		{current, now, true}, {current, old, false}, {historical, old, true},
		{historical, now, false}, {current, mixedReply, false}, {historical, mixedReply, false},
	} {
		if _, err := decodeSourceCreationLinkReceipt(http.StatusOK, trial.body, expected.Namespace, trial.anchor); (err == nil) != trial.want {
			t.Fatalf("receipt member escaped its exact selector family: %v", err)
		}
	}
}

func TestCreationLinkReceiptRejectsUnboundAmbiguousAndOversizedReplies(t *testing.T) {
	anchor, expected, _ := fixtureCreationLinkStatus(t)
	opaque, _ := json.Marshal(expected)
	good := fixtureCreationLinkStatusBody(t, anchor, string(opaque))
	for _, status := range []int{http.StatusAccepted, http.StatusNotFound, http.StatusServiceUnavailable} {
		if _, err := decodeSourceCreationLinkReceipt(status, good, expected.Namespace, anchor); !errors.Is(err, errSourceDeliveryReceiptProbe) {
			t.Fatalf("non-200 (%d) inferred authority: %v", status, err)
		}
	}
	for _, scenario := range []struct{ name, old, new string }{
		{"wrong_event", expected.Items[0].EventID, strings.Repeat("1", 64)},
		{"wrong_raw_hash", expected.Items[0].EventSHA256, strings.Repeat("2", 64)},
		{"wrong_record_hash", expected.Items[0].RecordHash, "sha256:" + strings.Repeat("3", 64)},
		{"changed_capture", expected.Items[0].Capture.GeneratedAt, "2026-01-01T00:00:00Z"},
		{"replacement_catalog", expected.Catalog.EventID, "sha256:" + strings.Repeat("4", 64)},
		{"wrong_body_hash", expected.CatalogInputBodySHA256, "sha256:" + strings.Repeat("5", 64)},
		{"wrong_sender_floor", expected.SenderCoverageSHA256, "sha256:" + strings.Repeat("6", 64)},
		{"wrong_namespace", expected.Namespace, "fixture_wp_"},
		{"unknown_state", `"committed"`, `"pending"`},
		{"not_a_woo_id", `"42"`, `"0042"`},
		{"duplicate_inner_key", `"state":"committed"`, `"state":"pending","state":"committed"`},
		{"unknown_inner_key", `"state":"committed"`, `"state":"committed","from_current_map":true`},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			changed := strings.Replace(string(opaque), scenario.old, scenario.new, 1)
			if changed == string(opaque) {
				t.Fatal("fixture did not change")
			}
			if _, err := decodeSourceCreationLinkReceipt(http.StatusOK, fixtureCreationLinkStatusBody(t, anchor, changed), expected.Namespace, anchor); !errors.Is(err, errSourceDeliveryReceiptProbe) {
				t.Fatalf("typed mismatch inferred authority: %v", err)
			}
		})
	}
	samples := [][]byte{
		[]byte(`{"success":true,"data":{"status":"applied"}}`),
		bytes.Replace(good, []byte(`"success": true`), []byte(`"success": false, "success": true`), 1),
		bytes.Replace(good, []byte(`"pending_products": 0`), []byte(`"pending_products": null`), 1),
		bytes.Replace(good, []byte(`"success"`), []byte(`"Success"`), 1),
		fixtureCreationLinkStatusBody(t, anchor, strings.Repeat("a", creationLinkOpaqueMaxBytes-1)), // quoting alone exceeds the inner bound
		append(bytes.Clone(good), bytes.Repeat([]byte(" "), creationLinkReceiptMaxBytes)...),
	}
	for i, body := range samples {
		if _, err := decodeSourceCreationLinkReceipt(http.StatusOK, body, expected.Namespace, anchor); !errors.Is(err, errSourceDeliveryReceiptProbe) {
			t.Fatalf("malformed status %d inferred authority: %v", i, err)
		}
	}
}
