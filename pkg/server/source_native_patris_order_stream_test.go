package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

func seedNativeOrderStreamFixture(t *testing.T, o *sourceDeliveryOutbox, scope nativePatrisOrderScope, start time.Time) string {
	t.Helper()
	history := nativeOrderFixtureDoc("9001", "101", "1", 1, 2, false)
	seed := nativePatrisOrderSnapshot{scope, true, start, 100, []nativePatrisOrderCandidate{history}}
	if n, err := o.recordNativePatrisOrders(scope, seed, true); n != 0 || err != nil {
		t.Fatalf("silent order baseline: %d %v", n, err)
	}
	doc := nativeOrderFixtureDoc("9003", "102", "1", 104, 106, false)
	next := nativePatrisOrderSnapshot{scope, true, start.Add(time.Second), 106, []nativePatrisOrderCandidate{doc}}
	if n, err := o.recordNativePatrisOrders(scope, next, false); n != 1 || err != nil {
		t.Fatalf("synthetic native order capture: %d %v", n, err)
	}
	return nativeOrderID(o.productCreations.state.SourceID, scope, doc.Document)
}

func TestNativePatrisOrderStreamFrozenABI(t *testing.T) {
	s, _, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	id := seedNativeOrderStreamFixture(t, o, nativeOrderFixtureScope(), start)
	orders := o.productCreations.state.NativeOrders
	raw, err := buildNativePatrisOrderStreamFrame(orders, id, 2)
	if err != nil || len(raw) != 1181 || lifecycleHash(raw) != "6240c84c8bfd600fe87713d069e3bdd7b54c71d5bb16534d8e5c786ab4d2aca4" {
		t.Fatal("the independently qualified outer bytes changed", err)
	}
	if orders.Seen[id].RawSHA != "ad95ca8198cc7af4252d97b510d6016fd7f1bfb6c0739a608169769299499cfd" ||
		o.productCreations.state.NativeOrderStream != nil || o.productCreations.state.Stream.Tail != 0 {
		t.Fatal("source original changed or local custody allocated a cursor")
	}
	if raw, _, err := o.nextCreationStreamFrameForNegotiated(true, true, true); raw != nil || err != nil {
		t.Fatal("an enabled receiver overrode the default-off producer", err)
	}
}

func TestNativePatrisOrderStreamReserveBeforeWrite(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	lifecycle := cfg.SendUpdates.LifecycleStream
	lifecycle.StreamNativeOrders = true
	lifecycle.NativeOrderBookSHA = nativeOrderFixtureScope().BookSHA
	lifecycle.NativeOrderFiscalYear = "1405"
	scope, _, err := nativePatrisOrderEnrollment(lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	seedNativeOrderStreamFixture(t, o, scope, start)
	j := o.productCreations
	owned := j.path
	// The existing journal is a regular file, so a child under it is
	// impossible to persist. No genuine frame or cursor may escape.
	j.path = filepath.Join(owned, "cannot-create-under-file")
	raw, recovery, err := o.nextCreationStreamFrameForNegotiated(true, true, true)
	j.path = owned
	if raw != nil || recovery || err == nil || j.state.NativeOrderStream != nil || j.state.Stream.Tail != 0 {
		t.Fatal("a frame or cursor escaped a failed persistence", err)
	}
	restored, err := newSourceDeliveryOutbox(s, path)
	if err != nil || restored.productCreations.state.NativeOrderStream != nil || restored.productCreations.state.Stream.Tail != 0 {
		t.Fatal("failed reservation altered durable custody", err)
	}
}

func TestNativePatrisOrderStreamMixedLostAckAfterProspectiveDisable(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	lifecycle := cfg.SendUpdates.LifecycleStream
	lifecycle.StreamNativeOrders = true
	if _, err := protectedCreationStreamConfig(cfg); err == nil {
		t.Fatal("sender enabled without explicit native enrollment")
	}
	lifecycle.NativeOrderBookSHA = nativeOrderFixtureScope().BookSHA
	lifecycle.NativeOrderFiscalYear = "1405"
	scope, enabled, err := nativePatrisOrderEnrollment(lifecycle)
	if err != nil || !enabled {
		t.Fatal("native source enrollment not qualified", err)
	}
	open := func() *sourceDeliveryOutbox {
		t.Helper()
		if err := s.config.Replace(cfg); err != nil {
			t.Fatal(err)
		}
		o, err := newSourceDeliveryOutbox(s, path)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	startSocket := func(o *sourceDeliveryOutbox) string {
		t.Helper()
		bound := &Server{sourceDeliveryOutbox: o}
		h := httptest.NewServer(http.HandlerFunc(bound.handleWebSocket))
		t.Cleanup(h.Close)
		return "ws" + strings.TrimPrefix(h.URL, "http") + "/ws"
	}
	o := open()
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	id := seedNativeOrderStreamFixture(t, o, scope, start)
	old := canonical.Product{ProductCode: lifecycleFixtureCode, Name: "fixture product 1"}
	products := []canonical.Product{baseline.Products[0], old}
	observeCreationStreamFixture(t, o, cfg, ackSnapshotAt(t, products, cfg.Canonical.SourceID, start.Add(2*time.Second)), start.Add(2*time.Second))
	url := startSocket(o)
	auth := http.Header{"Authorization": {"Bearer " + streamTestToken}}
	duplicates := auth.Clone()
	duplicates[nativeOrdersHeader] = []string{"1", "1"}
	conn := creationStreamTestDial(t, url, duplicates, http.StatusSwitchingProtocols)
	subscribeCreationStreamFixture(t, conn, baseline.Source.ID)
	first := readCreationStreamFixture(t, conn)
	var creation sourceCreationStreamFrame
	if json.Unmarshal(first, &creation) != nil || creation.Type != "creation" || creation.Cursor != 1 {
		t.Fatal("product did not retain the preassigned cursor")
	}
	productAck := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", creation.Cursor, creation.Original.EventID,
		creation.Original.EventSHA256, lifecycleHash(first), "committed"}
	if conn.WriteJSON(productAck) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("product receipt was not settled")
	}
	_ = conn.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("duplicate capability headers enabled an order")
	}
	waitCreationStreamClosed(t, conn, o)
	authOrder := auth.Clone()
	authOrder.Set(nativeOrdersHeader, "1")
	conn = creationStreamTestDial(t, url, authOrder, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 {
		t.Fatal("unsupported session reserved a cursor")
	}
	orderFrame := readCreationStreamFixture(t, conn)
	var offer nativePatrisOrderStreamFrame
	if json.Unmarshal(orderFrame, &offer) != nil || offer.Type != "order_created" ||
		offer.Cursor != 2 || offer.Original.EventID != id || offer.Authority.FloorRecord != 100 ||
		offer.Authority.FinalNoe != "1" || offer.Original.EventSHA256 != lifecycleHash(offer.Original.EventBytes) {
		t.Fatal("negotiated mixed order not delivered with exact type, cursor and authority")
	}
	orderAck := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", offer.Cursor, id, offer.Original.EventSHA256,
		lifecycleHash(orderFrame), "committed"}
	waitCreationStreamClosed(t, conn, o) // exact receipt unresolved
	o = open()
	url = startSocket(o)
	conn = creationStreamTestDial(t, url, authOrder, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 {
		t.Fatal("unknown receipt advanced on reopen")
	}
	statusMatch := func(raw []byte) bool {
		var status sourceCreationStreamStatus
		return json.Unmarshal(raw, &status) == nil && status == (sourceCreationStreamStatus{
			sourceCreationStreamSchema, "receipt_required", 2, id, orderAck.EventSHA, orderAck.FrameSHA})
	}
	if !statusMatch(readCreationStreamFixture(t, conn)) {
		t.Fatal("expected receipt selector instead of an implicit replay")
	}
	resume := orderAck
	resume.Type, resume.AdmissionState = "resume", "absent"
	wrong := resume
	wrong.FrameSHA = strings.Repeat("0", 64)
	if _, err := o.resumeCreationStreamFrameForNegotiated(wrong, true); !errors.Is(err, errSourceCreationStreamAck) {
		t.Fatal("mismatched absence was not refused")
	}
	if conn.WriteJSON(resume) != nil || !bytes.Equal(readCreationStreamFixture(t, conn), orderFrame) {
		t.Fatal("exact absence was not a byte-identical readback of the reservation")
	}
	waitCreationStreamClosed(t, conn, o)
	lifecycle.StreamNativeOrders = false
	o = open()
	url = startSocket(o)
	conn = creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 || !statusMatch(readCreationStreamFixture(t, conn)) {
		t.Fatal("reconcile-only status was lost after prospective disable")
	}
	if _, err := o.resumeCreationStreamFrameForNegotiated(resume, true); !errors.Is(err, errSourceCreationStreamAck) {
		t.Fatal("new admission was allowed after prospective disable")
	}
	if conn.WriteJSON(orderAck) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("exact known ACK did not settle the frozen offer after disable")
	}
	waitCreationStreamClosed(t, conn, o)
	o = open()
	url = startSocket(o)
	conn = creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 2 || hello.LastReceipt == nil || *hello.LastReceipt != orderAck {
		t.Fatal("durable last order receipt not exposed by hello")
	}
	products = append(products, canonical.Product{ProductCode: "000023456", Name: "fixture third"})
	observeCreationStreamFixture(t, o, cfg, ackSnapshotAt(t, products, cfg.Canonical.SourceID, start.Add(3*time.Second)), start.Add(3*time.Second))
	last := readCreationStreamFixture(t, conn)
	if json.Unmarshal(last, &creation) != nil || creation.Type != "creation" || creation.Cursor != 3 {
		t.Fatal("order custody impeded unrelated subsequent product")
	}
	lastAck := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", creation.Cursor, creation.Original.EventID,
		creation.Original.EventSHA256, lifecycleHash(last), "committed"}
	if conn.WriteJSON(lastAck) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("next product did not settle")
	}
	waitCreationStreamClosed(t, conn, o)
	lifecycle.StreamNativeOrders = true
	o = open()
	if raw, _, err := o.nextCreationStreamFrameForNegotiated(true, true, true); raw != nil || err != nil ||
		o.productCreations.state.Stream.Acked != 3 || o.productCreations.state.Stream.Tail != 3 ||
		len(o.productCreations.state.NativeOrderStream.Received) != 1 {
		t.Fatal("re-enabling replayed a completed or baseline order", err)
	}
}
