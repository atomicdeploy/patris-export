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

func seedNativeInvoicePDFStreamFixture(t *testing.T, o *sourceDeliveryOutbox, dir, scope string, at time.Time) string {
	t.Helper()
	j := o.productCreations
	spool := filepath.Join(t.TempDir(), "fictional-custody")
	old := nativePDFFixture("known pre-floor container")
	putNativePDFFixture(t, filepath.Join(dir, "historical.pdf"), old, at.Add(-time.Hour))
	floor, pending, _, err := scanNativeInvoicePDFs(dir, spool, j.state.SourceID, scope, nil, at)
	if err != nil || pending {
		t.Fatal("silent synthetic PDF floor failed", err)
	}
	fresh := nativePDFFixture("fictional ready after floor")
	putNativePDFFixture(t, filepath.Join(dir, "candidate.pdf"), fresh, at.Add(time.Second))
	next, pending, _, err := scanNativeInvoicePDFs(dir, spool, j.state.SourceID, scope, floor, at.Add(3*time.Second))
	if err != nil || pending {
		t.Fatal("synthetic original capture failed", err)
	}
	candidate := j.state
	candidate.NativeInvoicePDFs = next
	if err := j.persist(candidate); err != nil {
		t.Fatal("could not persist native source event", err)
	}
	return lifecycleHash(fresh)
}

func TestNativeInvoicePDFStreamFrozenSourceAndDefaultOff(t *testing.T) {
	s, _, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	scope := "sha256:" + lifecycleHash([]byte("fictional approved Zan scope for ABI only"))
	digest := seedNativeInvoicePDFStreamFixture(t, o, t.TempDir(), scope, start)
	state := o.productCreations.state
	raw, err := buildNativeInvoicePDFStreamFrame(state.NativeInvoicePDFs, state.SourceID, digest, 2)
	if err != nil || len(raw) != 843 || lifecycleHash(raw) != "e3ade760bd016a85c790ce10f5c44e99de3cbd8a75629c806b207d54f5a2b109" ||
		lifecycleHash([]byte(state.NativeInvoicePDFs.Digests[digest])) != "eb78ee7a30f0d43387b7ce4406ff6ca13a5af529626754b910a461691955ccfb" {
		t.Fatal("settled metadata wire bytes changed", err)
	}
	if raw, _, err := o.nextCreationStreamFrameWithInvoices(true, true, true, true); raw != nil || err != nil ||
		o.productCreations.state.NativeInvoicePDFStream != nil || o.productCreations.state.Stream.Tail != 0 {
		t.Fatal("receiver opt-in overrode default-off producer", err)
	}
	cfg.SendUpdates.LifecycleStream.StreamNativeInvoicePDFs = true
	if _, err := protectedCreationStreamConfig(cfg); err == nil {
		t.Fatal("PDF stream enabled without explicit local observation scope")
	}
}

func TestNativeInvoicePDFStreamMixedLostAckAndOffReconciliation(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	settings := cfg.SendUpdates.LifecycleStream
	dir := t.TempDir()
	settings.NativeInvoicePDFDirectory = dir
	settings.NativeInvoicePDFScopeSHA = nativePDFScope(dir)
	settings.StreamNativeInvoicePDFs = true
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
	socket := func(o *sourceDeliveryOutbox) string {
		t.Helper()
		bound := &Server{sourceDeliveryOutbox: o}
		h := httptest.NewServer(http.HandlerFunc(bound.handleWebSocket))
		t.Cleanup(h.Close)
		return "ws" + strings.TrimPrefix(h.URL, "http") + "/ws"
	}
	o := open()
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	digest := seedNativeInvoicePDFStreamFixture(t, o, dir, settings.NativeInvoicePDFScopeSHA, start)
	owner := o.productCreations
	exactPath := owner.path
	// Prove that inability to persist the one reservation cannot emit bytes
	// or move the existing or local PDF receipt clocks.
	owner.path = filepath.Join(exactPath, "cannot-create-under-file")
	raw, recovery, err := o.nextCreationStreamFrameWithInvoices(true, true, true, true)
	owner.path = exactPath
	if raw != nil || recovery || err == nil || owner.state.NativeInvoicePDFStream != nil || owner.state.Stream.Tail != 0 {
		t.Fatal("unpersisted PDF reservation escaped", err)
	}

	products := []canonical.Product{baseline.Products[0], {ProductCode: lifecycleFixtureCode, Name: "fixture product one"}}
	observeCreationStreamFixture(t, o, cfg, ackSnapshotAt(t, products, cfg.Canonical.SourceID, start.Add(4*time.Second)), start.Add(4*time.Second))
	url := socket(o)
	auth := http.Header{"Authorization": {"Bearer " + streamTestToken}}
	duplicates := auth.Clone()
	duplicates.Add(nativeInvoicePDFHeader, "1")
	duplicates.Add(nativeInvoicePDFHeader, "1")
	conn := creationStreamTestDial(t, url, duplicates, http.StatusSwitchingProtocols)
	subscribeCreationStreamFixture(t, conn, baseline.Source.ID)
	first := readCreationStreamFixture(t, conn)
	var creation sourceCreationStreamFrame
	if json.Unmarshal(first, &creation) != nil || creation.Type != "creation" || creation.Cursor != 1 {
		t.Fatal("assigned product did not retain the next cursor")
	}
	productAck := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", creation.Cursor, creation.Original.EventID,
		creation.Original.EventSHA256, lifecycleHash(first), "committed"}
	if conn.WriteJSON(productAck) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("product receipt did not settle")
	}
	_ = conn.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("duplicate capability headers enabled PDF metadata")
	}
	waitCreationStreamClosed(t, conn, o)

	negotiated := auth.Clone()
	negotiated.Set(nativeInvoicePDFHeader, "1")
	conn = creationStreamTestDial(t, url, negotiated, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 {
		t.Fatal("unsupported session reserved a cursor")
	}
	exactFrame := readCreationStreamFixture(t, conn)
	var frame nativeInvoicePDFStreamFrame
	var native nativeInvoicePDFEvent
	if json.Unmarshal(exactFrame, &frame) != nil || frame.Type != "invoice_pdf_ready" || frame.Cursor != 2 ||
		json.Unmarshal(frame.Original.EventBytes, &native) != nil || native.FileSHA != "sha256:"+digest ||
		native.ScopeSHA != settings.NativeInvoicePDFScopeSHA || frame.Original.EventSHA256 != lifecycleHash(frame.Original.EventBytes) ||
		bytes.Contains(frame.Original.EventBytes, []byte("%PDF-")) ||
		bytes.Contains(frame.Original.EventBytes, []byte("candidate.pdf")) || bytes.Contains(frame.Original.EventBytes, []byte(`"path":`)) {
		t.Fatal("wrong negotiated metadata or a source path/body escaped")
	}
	receipt := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", frame.Cursor, frame.Original.EventID,
		frame.Original.EventSHA256, lifecycleHash(exactFrame), "committed"}
	selector := func(raw []byte) bool {
		var got sourceCreationStreamStatus
		return json.Unmarshal(raw, &got) == nil && got == (sourceCreationStreamStatus{
			sourceCreationStreamSchema, "receipt_required", 2, receipt.EventID, receipt.EventSHA, receipt.FrameSHA})
	}
	waitCreationStreamClosed(t, conn, o)
	o = open()
	url = socket(o)
	conn = creationStreamTestDial(t, url, negotiated, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 || !selector(readCreationStreamFixture(t, conn)) {
		t.Fatal("there was an implicit replay or receipt cursor advance after the missing ACK")
	}
	absence := receipt
	absence.Type, absence.AdmissionState = "resume", "absent"
	wrong := absence
	wrong.EventSHA = strings.Repeat("0", 64)
	if _, err := o.resumeCreationStreamFrameWithInvoices(wrong, true, true); !errors.Is(err, errSourceCreationStreamAck) {
		t.Fatal("mismatched absence was not refused")
	}
	if conn.WriteJSON(absence) != nil || !bytes.Equal(readCreationStreamFixture(t, conn), exactFrame) {
		t.Fatal("exact absence was not a byte-identical readback of the reservation")
	}
	waitCreationStreamClosed(t, conn, o)
	settings.StreamNativeInvoicePDFs = false
	o = open()
	url = socket(o)
	conn = creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 1 || !selector(readCreationStreamFixture(t, conn)) {
		t.Fatal("reconcile-only status was lost after prospective disable")
	}
	if _, err := o.resumeCreationStreamFrameWithInvoices(absence, true, true); !errors.Is(err, errSourceCreationStreamAck) {
		t.Fatal("prospective disable allowed new admission from absence")
	}
	if conn.WriteJSON(receipt) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("exact committed ACK did not settle frozen PDF metadata after disable")
	}
	waitCreationStreamClosed(t, conn, o)

	o = open()
	url = socket(o)
	conn = creationStreamTestDial(t, url, auth, http.StatusSwitchingProtocols)
	if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 2 || hello.LastReceipt == nil || *hello.LastReceipt != receipt {
		t.Fatal("durable last PDF receipt was not returned by hello")
	}
	products = append(products, canonical.Product{ProductCode: "000023456", Name: "fixture third"})
	observeCreationStreamFixture(t, o, cfg, ackSnapshotAt(t, products, cfg.Canonical.SourceID, start.Add(5*time.Second)), start.Add(5*time.Second))
	last := readCreationStreamFixture(t, conn)
	if json.Unmarshal(last, &creation) != nil || creation.Type != "creation" || creation.Cursor != 3 {
		t.Fatal("PDF readiness blocked a later product")
	}
	lastAck := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", creation.Cursor, creation.Original.EventID,
		creation.Original.EventSHA256, lifecycleHash(last), "committed"}
	if conn.WriteJSON(lastAck) != nil || !bytes.Contains(readCreationStreamFixture(t, conn), []byte(`"type":"acknowledged"`)) {
		t.Fatal("subsequent product did not settle")
	}
	waitCreationStreamClosed(t, conn, o)
	settings.StreamNativeInvoicePDFs = true
	o = open()
	if raw, _, err := o.nextCreationStreamFrameWithInvoices(true, true, true, true); raw != nil || err != nil ||
		o.productCreations.state.Stream.Acked != 3 || o.productCreations.state.Stream.Tail != 3 ||
		len(o.productCreations.state.NativeInvoicePDFStream.Received) != 1 {
		t.Fatal("re-enabling replayed a completed or silent PDF", err)
	}
}
