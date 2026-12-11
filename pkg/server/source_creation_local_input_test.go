package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestLocalPatrisCreationReachesWebSocketDuringPricingOutage(t *testing.T) {
	pricingEntered := make(chan struct{}, 1)
	answer := make(chan bool)
	requestCtx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	owner := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/integration/catalog") {
			t.Errorf("unexpected owner path: %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case pricingEntered <- struct{}{}:
		case <-requestCtx.Done():
			return
		}
		select {
		case positive := <-answer:
			if positive {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"data":{"schema":"digitalogic.integration-catalog","revision":"r1","currency":{"local":"IRT","cny_to_local":29000,"cny_to_irt":29000},"pricing":{"authority":"php","formula_id":"landed_price"},"selected_warehouses":[],"shipping_methods":[]}}`)
			} else {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case <-requestCtx.Done():
		}
	}))
	defer owner.Close()
	defer stop()
	s, path, cfg, _, baselineTime := protectedRuntimeFixture(t, owner.URL)
	baselineRow := map[string]interface{}{"Code": "102001011", "Name": "existing article", "ANBAR1": 1}
	productRow := map[string]interface{}{"Code": lifecycleFixtureCode, "Name": "actual first fixture title", "ANBAR1": 3}
	localOptions := s.recordOptions()
	localOptions.GeneratedAt, localOptions.CatalogProvider = baselineTime, localPatrisCaptureProvider{}
	baselineResult, err := recordpipe.BuildContext(t.Context(), []map[string]interface{}{baselineRow}, "kala.db", localOptions)
	if err != nil || baselineResult.Contract == nil || baselineResult.Contract.InputMode != canonical.InputModePatrisInputs {
		t.Fatalf("cannot build exact Patris input baseline: %v", err)
	}
	baseline := baselineResult.Contract
	cfg.SendUpdates.CreationLink.Baseline = updateout.CreationLinkBaseline{EventID: baseline.EventID, Revision: baseline.Source.Revision, GeneratedAt: baseline.GeneratedAt}
	cfg.SendUpdates.LifecycleStream = &updateout.LifecycleStreamConfig{Enabled: true, ConsumerID: streamTestConsumer, TokenEnv: streamTestTokenEnv, NotifyTelegram: true}
	cfg.Canonical.Pricing.Digitalogic.Timeout = "10s"
	t.Setenv(streamTestTokenEnv, streamTestToken)
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = o
	s.dataSource = &canonicalProjectionTestSource{path: "kala.db", rows: []map[string]interface{}{baselineRow, productRow}}
	setProvider := func() {
		material, _ := json.Marshal(cfg.Canonical.Pricing)
		s.catalogProviderKey = string(material) + s.pricingCommandFingerprint(cfg)
		s.catalogProvider = pricingcatalog.NewProviderWithHTTPClient(cfg.Canonical.Pricing, owner.Client())
	}
	setProvider()
	observeCreationStreamFixture(t, o, cfg, baseline, baselineTime)
	listener := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
	defer listener.Close()
	conn := creationStreamTestDial(t, "ws"+strings.TrimPrefix(listener.URL, "http")+"/ws", http.Header{"Authorization": {"Bearer " + streamTestToken}}, http.StatusSwitchingProtocols)
	defer conn.Close()
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 0 {
		t.Fatal("silent enrollment did not start at zero")
	}
	observed := time.Now().Add(-time.Second)
	result := make(chan error, 1)
	go func() { result <- s.broadcastUpdateContext(requestCtx, observed) }()
	select {
	case <-pricingEntered: // price authority is deliberately still blocked
	case err := <-result:
		t.Fatalf("watch returned before reaching actual pricing authority: %v", err)
	case <-requestCtx.Done():
		t.Fatal("pricing authority was not reached")
	}
	raw := readCreationStreamFixture(t, conn)
	var frame sourceCreationStreamFrame
	if json.Unmarshal(raw, &frame) != nil || frame.Cursor != 1 || frame.Original.EventID != lifecycleFixtureID ||
		frame.Product == nil || frame.Product.Title != productRow["Name"] || frame.Original.EventSHA256 != lifecycleHash(frame.Original.EventBytes) {
		t.Fatal("direct frame did not carry immutable first source facts during the pricing block")
	}
	answer <- false
	if err := <-result; err == nil {
		t.Fatal("strict catalog projection bypassed the failed pricing owner")
	}
	o.mu.Lock()
	pending := o.state.Active != nil
	first := o.productCreations.state.Seen[lifecycleFixtureCode]
	proof := o.productCreations.state.LocalPatrisInput
	o.mu.Unlock()
	if pending || first == nil || first.CatalogAnchor != "" || first.Witness.RecordHash != frame.RecordHash || proof == nil || proof.EventID != baseline.EventID {
		t.Fatal("local capture staged a catalog effect or lacked a durable local input proof")
	}
	// Recovered, real pricing catalogue supplies the same raw Patris row.
	// It may queue regular reconciliation but must not replace the first event.
	setProvider()
	go func() { result <- s.dispatchSourceSnapshot(requestCtx, time.Now(), "fixture", observed) }()
	select {
	case <-pricingEntered:
	case err := <-result:
		t.Fatalf("recovery returned before reaching actual pricing authority: %v", err)
	case <-requestCtx.Done():
		t.Fatal("recovered pricing authority was not reached")
	}
	answer <- true
	if err := <-result; err != nil {
		t.Fatalf("strict recovered pricing could not prepare the same raw input: %v", err)
	}
	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil || reopened.state.Active == nil || reopened.productCreations.captured != 1 ||
		reopened.productCreations.state.Seen[lifecycleFixtureCode].Delivery.EventSHA256 != frame.Original.EventSHA256 {
		t.Fatalf("restart changed first capture or did not retain the recovered catalog input: %v", err)
	}
	matched := false
	for _, row := range reopened.state.Active.Event.SnapshotContract.Products {
		if row.ProductCode == lifecycleFixtureCode && row.RecordHash == frame.RecordHash {
			matched = true
		}
	}
	if !matched {
		t.Fatal("strict catalog recovery did not match the first Patris row hash")
	}
	if err := reopened.retainNativeCatalogHeadLocked(sourceDeliveryOutboxEntry{}, false); err != nil {
		t.Fatal(err)
	}
	reopened, err = newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	proof = localPatrisInputProof(reopened.productCreations)
	if reopened.productCreations.state.NativeHead != nil || proof == nil || proof.EventID != baseline.EventID {
		t.Fatal("loss of the current native head discarded the qualified local projection policy")
	}
}

func TestLocalPatrisCreationRequiresSeedAndApprovedInputMode(t *testing.T) {
	s, _, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	if localPatrisInputProof(o.productCreations) != nil {
		t.Fatal("unenrolled input could be captured as history")
	}
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	if baseline.InputMode != canonical.InputModeGoProjection || localPatrisInputProof(o.productCreations) != nil {
		t.Fatal("Go-priced input was misclassified for early Patris capture")
	}
}
