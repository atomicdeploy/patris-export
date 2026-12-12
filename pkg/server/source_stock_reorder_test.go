package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestStockReorderWatcherUsesSameAuthenticatedStreamDuringPricingOutage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	entered, finish := make(chan struct{}, 1), make(chan struct{})
	owner := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
		}
		select {
		case <-finish:
		case <-ctx.Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer owner.Close()
	s, path, cfg, _, baselineAt := protectedRuntimeFixture(t, owner.URL)
	sku := "000002345"
	pair := func(stock, point interface{}) []map[string]interface{} {
		return []map[string]interface{}{
			{"Code": sku, "Name": "fixture stock item", "ANBAR1": 10, "ALLANBAR": stock, "Sefaresh": point},
			{"Code": "103001011", "Name": "fixture initial low", "ALLANBAR": -1, "Sefaresh": 0},
		}
	}
	opts := s.recordOptions()
	opts.GeneratedAt, opts.CatalogProvider = baselineAt, localPatrisCaptureProvider{}
	result, err := recordpipe.BuildContext(ctx, pair(10, 10), "kala.db", opts)
	if err != nil || result.Contract == nil || result.Contract.InputMode != canonical.InputModePatrisInputs {
		t.Fatal("cannot qualify Patris input", err)
	}
	baseline := result.Contract
	cfg.SendUpdates.CreationLink.Baseline = updateout.CreationLinkBaseline{
		EventID: baseline.EventID, Revision: baseline.Source.Revision, GeneratedAt: baseline.GeneratedAt,
	}
	cfg.SendUpdates.LifecycleStream = &updateout.LifecycleStreamConfig{
		Enabled: true, ConsumerID: streamTestConsumer, TokenEnv: streamTestTokenEnv, NotifyTelegram: true,
	}
	cfg.Canonical.Pricing.Digitalogic.Timeout = "10s"
	t.Setenv(streamTestTokenEnv, streamTestToken)
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		if err := s.config.Replace(cfg); err != nil {
			t.Fatal(err)
		}
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		s.sourceDeliveryOutbox = o
		return o
	}
	o := open()
	observeCreationStreamFixture(t, o, cfg, baseline, baselineAt)
	at := time.Now().UTC().Add(-40 * time.Second)
	observe := func(stock, point interface{}, real bool) {
		t.Helper()
		at = at.Add(time.Second)
		if err := s.captureLocalPatrisCreation(ctx, s.recordOptions(), pair(stock, point), "kala.db", at, real); err != nil {
			t.Fatal(err)
		}
	}
	observe(9, 10, true)
	if o.productCreations.state.StockReorder != nil {
		t.Fatal("default-off produced stock custody")
	}
	cfg.SendUpdates.LifecycleStream.TrackStockReorder = true
	o = open()
	observe(10, 10, false) // startup floor; legacy negative stock already below zero
	if state := o.productCreations.state.StockReorder; state == nil || len(state.Queued) != 0 || len(state.Observed) != 2 {
		t.Fatal("first sample was not a quiet exact baseline")
	}
	at = at.Add(time.Second)
	s.dataSource = &canonicalProjectionTestSource{path: "kala.db", rows: pair(9, 10)}
	spec, _ := json.Marshal(cfg.Canonical.Pricing)
	s.catalogProviderKey = string(spec) + s.pricingCommandFingerprint(cfg)
	s.catalogProvider = pricingcatalog.NewProviderWithHTTPClient(cfg.Canonical.Pricing, owner.Client())
	got := make(chan error, 1)
	go func() { got <- s.broadcastUpdateContext(ctx, at) }()
	select {
	case <-entered: // authority is blocked while both durable observer and socket operate
	case err := <-got:
		t.Fatalf("watch did not reach actual pricing request: %v", err)
	case <-ctx.Done():
		t.Fatal("no remote-pricing attempt")
	}
	if raw, _, err := o.nextCreationStreamFrameForConsumer(true); err != nil || raw != nil || o.productCreations.state.Stream.Tail != 0 {
		t.Fatal("old consumer allocated a new cursor for an unsupported frame", err)
	}
	makeSocket := func() (*httptest.Server, string) {
		t.Helper()
		listener := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
		t.Cleanup(listener.Close)
		return listener, "ws" + strings.TrimPrefix(listener.URL, "http") + "/ws"
	}
	listener, socket := makeSocket()
	header := http.Header{"Authorization": {"Bearer " + streamTestToken}, trackedStockReorderHeader: {"1"}}
	conn := creationStreamTestDial(t, socket, header, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 0 {
		t.Fatal("unexpected baseline frame")
	}
	exact := readCreationStreamFixture(t, conn)
	var frame sourceStockReorderFrame
	if json.Unmarshal(exact, &frame) != nil || frame.Type != sourceStockReorderType || frame.Cursor != 1 {
		t.Fatal("wrong negotiated frame")
	}
	o.mu.Lock()
	event, valid := decodeStockReorderEvent(frame.Original.EventBytes, o.productCreations.state)
	ack, _, validOffer := o.productCreations.state.StockReorder.Pending.receipt()
	catalogPending := o.state.Active != nil
	o.mu.Unlock()
	if !valid || !validOffer || catalogPending || event.ProductCode != sku || event.Previous != (sourceStockReorderPair{10, 10}) ||
		event.Current != (sourceStockReorderPair{9, 10}) || event.ObservedAt != at.Format(time.RFC3339Nano) {
		t.Fatal("no exact crossing from first authoritative sample during pricing outage")
	}
	close(finish)
	if err := <-got; err == nil {
		t.Fatal("watch incorrectly declared Woo pricing ready")
	}
	if filename := os.Getenv("PATRIS_EXPORT_STOCK_REORDER_FRAME"); filename != "" {
		file, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewEncoder(file).Encode(map[string]any{"frame_base64": exact, "ack": ack})
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatal("fixture export failed", err, closeErr)
		}
	}
	waitCreationStreamClosed(t, conn, o)
	listener.Close()
	o = open()
	_, socket = makeSocket()
	conn = creationStreamTestDial(t, socket, header, http.StatusSwitchingProtocols)
	subscribeCreationStreamFixture(t, conn, baseline.Source.ID)
	var need sourceCreationStreamStatus
	if json.Unmarshal(readCreationStreamFixture(t, conn), &need) != nil || need.Type != "receipt_required" ||
		need.FrameSHA != ack.FrameSHA || need.EventID != ack.EventID {
		t.Fatal("lost response lacked exact selector")
	}
	wrong := ack
	wrong.FrameSHA = strings.Repeat("0", 64)
	if o.acknowledgeCreationStreamForCapabilities(wrong, true) == nil {
		t.Fatal("wrong receipt retired an unaccepted episode")
	}
	resume := ack
	resume.Type, resume.AdmissionState = "resume", "absent"
	if conn.WriteJSON(resume) != nil || !bytes.Equal(readCreationStreamFixture(t, conn), exact) {
		t.Fatal("exact absence did not allow byte-identical readback")
	}
	if conn.WriteJSON(ack) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("broker custody ACK did not durably advance cursor")
	}
	waitCreationStreamClosed(t, conn, o)
	o = open()
	reorder := o.productCreations.state.StockReorder
	if reorder.AckCount != 1 || reorder.Pending != nil || len(reorder.Queued) != 0 || *reorder.LastAck != ack ||
		o.productCreations.state.Stream.Acked != 1 {
		t.Fatal("committed custody changed across restart")
	}
	observe(8, 10, true)  // still below
	observe(8, nil, true) // missing point invalidates comparison
	observe(8, 10, true)  // first valid after gap
	observe(10, 10, true) // equality exits below
	observe(9, 10, false) // overflow/startup: no real crossing
	observe(8, 10, true)  // baseline still below
	if len(o.productCreations.state.StockReorder.Queued) != 0 {
		t.Fatal("continued low, gap, or quiet baseline produced a false alert")
	}
	observe(10, 10, true)
	observe(10, 11, true) // threshold rising alone is a genuine crossing
	observe(11, 11, true) // first genuine episode must not be coalesced away
	observe(10, 11, true) // re-entry before first new ACK
	if len(o.productCreations.state.StockReorder.Queued) != 2 {
		t.Fatal("separate crossing episodes not retained")
	}
	for cursor := uint64(2); cursor <= 3; cursor++ {
		raw, receiptOnly, err := o.nextCreationStreamFrameForCapabilities(true, true)
		next, _, ok := o.productCreations.state.StockReorder.Pending.receipt()
		if err != nil || receiptOnly || raw == nil || !ok || next.Cursor != cursor || next.EventID == ack.EventID ||
			o.acknowledgeCreationStreamForCapabilities(next, true) != nil {
			t.Fatal("no fresh, contiguous exact receipt")
		}
		ack = next
	}
	observe(11, 11, true)
	o = open()
	observe(10, 11, true) // first sample even if a resumed watcher missed its startup callback
	if len(o.productCreations.state.StockReorder.Queued) != 0 {
		t.Fatal("restart inferred a crossing through unobserved downtime")
	}
}

func TestStockReorderNeedsAnUnambiguousNativeNumericPair(t *testing.T) {
	code := "000002345"
	a, b := float64(-1), float64(0)
	r := map[string]interface{}{"Code": code, "ALLANBAR": a, "Sefaresh": b}
	record := canonical.Product{ProductCode: code, RecordHash: "sha256:" + strings.Repeat("a", 64),
		TotalStock: &a, MinimumStock: &b}
	snapshot := &canonical.Envelope{Products: []canonical.Product{record}}
	if pair, exists := stockReorderRows([]map[string]interface{}{r}, snapshot)[code]; !exists || pair.Stock != -1 || pair.Point != 0 {
		t.Fatal("valid signed stock or true zero point was discarded")
	}
	for label, raw := range map[string][]map[string]interface{}{
		"missing":         {{"Code": code, "ANBAR1": -1, "Sefaresh": 0}},
		"null":            {{"Code": code, "ALLANBAR": nil, "Sefaresh": 0}},
		"alias":           {{"Code": code, "total_stock": -1, "minimum_stock": 0}},
		"digit string":    {{"Code": code, "ALLANBAR": "-1", "Sefaresh": 0}},
		"duplicate":       {r, {"Code": code}},
		"mapped mismatch": {{"Code": code, "ALLANBAR": -2, "Sefaresh": 0}},
	} {
		t.Run(label, func(t *testing.T) {
			if len(stockReorderRows(raw, snapshot)) != 0 {
				t.Fatal("unproved pair reached the observer")
			}
		})
	}
	snapshot.QuarantinedCodes = []string{code}
	if len(stockReorderRows([]map[string]interface{}{r}, snapshot)) != 0 {
		t.Fatal("quarantine or structural exclusion bypass")
	}
}
