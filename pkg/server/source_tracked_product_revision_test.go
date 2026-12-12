package server

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
)

func TestTrackedProductRevisionUsesOneParentAndOnlyPermittedPatrisFacts(t *testing.T) {
	s, _, cfg, base, at := creationStreamFixture(t)
	cfg.SendUpdates.LifecycleStream.NotifyTelegram = true
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	o, err := newSourceDeliveryOutbox(s, s.sourceDeliveryOutbox.path)
	if err != nil {
		t.Fatal(err)
	}
	observeCreationStreamFixture(t, o, cfg, base, at)
	makeSnapshot := func(name string, stock int, when time.Time, extra ...map[string]interface{}) *canonical.Envelope {
		t.Helper()
		c := canonical.DefaultConfig()
		c.SourceID = cfg.Canonical.SourceID
		c.Pricing = pricingcatalog.Config{Mode: pricingcatalog.ModeDigitalogic, Digitalogic: pricingcatalog.DigitalogicConfig{BaseURL: "https://site.invalid"}}
		rows := append([]map[string]interface{}{
			{"Code": lifecycleFixtureCode, "Name": name, "Serial": "test-series", "ALLANBAR": stock},
			{"Code": base.Products[0].ProductCode, "Name": "existing baseline", "ALLANBAR": 1},
		}, extra...)
		_, out, e := canonical.TransformContext(t.Context(), rows, "kala.db", c, localPatrisCaptureProvider{}, when)
		if e != nil || out.InputMode != canonical.InputModePatrisInputs {
			t.Fatalf("fixture mode: %v", e)
		}
		return out
	}
	first := makeSnapshot("First safe title", 0, at.Add(time.Second))
	observeCreationStreamFixture(t, o, cfg, first, at.Add(time.Second))
	row := o.productCreations.state.Seen[lifecycleFixtureCode]
	previousEventSHA := row.Delivery.EventSHA256
	raw, _, err := o.nextCreationStreamFrame()
	if err != nil {
		t.Fatal(err)
	}
	changed := makeSnapshot("عنوان تازه", 1, at.Add(3*time.Second))
	if e, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, nil, changed); e != nil || err != nil {
		t.Fatal("unacknowledged first observation allowed edit")
	}
	if err := o.acknowledgeCreationStream(sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 1, row.EventID, row.Delivery.EventSHA256, lifecycleHash(raw), "committed"}); err != nil {
		t.Fatal(err)
	}
	for i, c := range []string{lifecycleFixtureCode, base.Products[0].ProductCode} {
		if e, err := prepareSourceTrackedProductRevision(i != 0, o.productCreations.state, c, nil, changed); e != nil || err != nil {
			t.Fatal("disabled or baseline-only observation allowed edit")
		}
	}
	stockOnly := makeSnapshot("First safe title", 87, at.Add(2*time.Second))
	stockRevision, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, nil, stockOnly)
	if err != nil || stockRevision == nil || stockRevision.Current.FactsSHA != stockRevision.Previous.FactsSHA || strings.Contains(stockRevision.FactsJSON, "stock") {
		t.Fatal("Patris raw revision did not advance without disclosing stock or changing permitted staff facts")
	}
	e, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, nil, changed)
	if err != nil || e == nil {
		t.Fatalf("valid revision did not prepare: %v", err)
	}
	if e.Type != "product.updated" || e.Intent != "edit_only" || e.Parent.EventID != row.EventID || e.Parent.EventSHA != previousEventSHA || e.EventID == row.EventID ||
		e.Previous.Revision != 0 || e.Current.Revision != 1 || e.Current.FactsSHA != "sha256:"+lifecycleHash([]byte(e.FactsJSON)) ||
		!strings.Contains(e.FactsJSON, "عنوان تازه") || strings.Contains(e.FactsJSON, "stock") || strings.Contains(e.FactsJSON, "price") {
		t.Fatal("revision lost the exact parent, leaked raw fields or did not use an edit-only chain")
	}
	id := e.EventID
	e.EventID = ""
	scratch, _ := json.Marshal(e)
	e.EventID = id
	if lifecycleHash(scratch) != id || row.Delivery.EventSHA256 != previousEventSHA {
		t.Fatal("revision identity was not exact or changed the old creation")
	}
	var frame sourceTrackedProductUpdateFrame
	wire, err := sourceTrackedProductUpdateFrameBytes(2, e)
	if err != nil || json.Unmarshal(wire, &frame) != nil || frame.Type != "update" || frame.Cursor != 2 || frame.Parent != e.Parent ||
		frame.Previous.SourceRevision != row.SourceRevision || frame.Previous.RecordHash != row.Witness.RecordHash ||
		frame.Original.EventSHA256 != lifecycleHash(frame.Original.EventBytes) || frame.Original.EventID != id || string(frame.Product) != e.FactsJSON {
		t.Fatal("frame lost exact durable identity or allowed an untyped offer")
	}
	poisoned := *e
	poisoned.Previous.RecordHash = e.Current.RecordHash
	if forged, err := sourceTrackedProductUpdateFrameBytes(2, &poisoned); forged != nil || err == nil {
		t.Fatal("a rewritten ancestor was offered under the original update identity")
	}
	re, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, nil, changed)
	if err != nil || re.EventID != id {
		t.Fatal("same snapshot did not generate the same leaf")
	}
	later := makeSnapshot("Third safe title", 0, at.Add(4*time.Second))
	again, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, &e.Current, later)
	if err != nil || again == nil || again.Previous != e.Current || again.Current.Revision != 2 || again.Parent != e.Parent {
		t.Fatal("ordered chained edit not generated")
	}
	if stale, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, &e.Current, first); stale != nil || err != nil {
		t.Fatal("stale snapshot generated edit")
	}
	if path := os.Getenv("PATRIS_FIXTURE_EXPORT_TRACKED_REVISION_JSON"); path != "" {
		// Synthetic contract export only. The test owns a fresh local file;
		// none of these records or frame bytes comes from a running process.
		latestStock := makeSnapshot("Third safe title", 22, at.Add(5*time.Second))
		sameFacts, err := prepareSourceTrackedProductRevision(true, o.productCreations.state, lifecycleFixtureCode, &again.Current, latestStock)
		if err != nil || sameFacts == nil || sameFacts.Current.FactsSHA != again.Current.FactsSHA {
			t.Fatal("raw-only synthetic variant did not retain the same safe facts")
		}
		type vector struct {
			Label string `json:"label"`
			SHA   string `json:"sha256"`
			Body  []byte `json:"raw_base64"`
		}
		frames := []vector{{"creation", lifecycleHash(raw), raw}, {"update1", lifecycleHash(wire), wire}}
		for i, candidate := range []*sourceTrackedProductRevision{again, sameFacts} {
			b, err := sourceTrackedProductUpdateFrameBytes(uint64(i+3), candidate)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, vector{[]string{"update2", "raw_only_no_render_change"}[i], lifecycleHash(b), b})
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := json.NewEncoder(f).Encode(frames); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("journal and exact acknowledgement survive reconnect", func(t *testing.T) {
		if ok, err := o.reserveTrackedProductRevision(false, lifecycleFixtureCode, changed); ok || err != nil {
			t.Fatal("disabled path reserved a revision")
		}
		if ok, err := o.reserveTrackedProductRevision(true, lifecycleFixtureCode, changed); !ok || err != nil {
			t.Fatalf("reserve first update: %v", err)
		}
		if ok, err := o.reserveTrackedProductRevision(true, lifecycleFixtureCode, later); ok || err != nil {
			t.Fatal("unconfirmed revision replaced the original reservation")
		}
		reopen := func() {
			t.Helper()
			var err error
			o, err = newSourceDeliveryOutbox(s, o.path)
			if err != nil {
				t.Fatalf("native journal reopen: %v", err)
			}
		}
		reopen()
		framed, receiptOnly, err := o.nextCreationStreamFrame()
		if err != nil || receiptOnly || !bytes.Equal(framed, wire) {
			t.Fatalf("exact update bytes not offered after restart: %v", err)
		}
		reopen()
		selector, receiptOnly, err := o.nextCreationStreamFrame()
		var status sourceCreationStreamStatus
		if err != nil || !receiptOnly || json.Unmarshal(selector, &status) != nil || status.Type != "receipt_required" ||
			status.Cursor != 2 || status.EventID != id || status.FrameSHA != lifecycleHash(wire) {
			t.Fatal("reconnect reoffered or lost original reserved update")
		}
		ack := sourceCreationStreamAck{sourceCreationStreamSchema, "ack", 2, id, frame.Original.EventSHA256, lifecycleHash(wire), "committed"}
		wrong := ack
		wrong.FrameSHA = lifecycleHash(raw)
		if err := o.acknowledgeCreationStream(wrong); err == nil {
			t.Fatal("mismatched receipt advanced the cursor")
		}
		resume := ack
		resume.Type, resume.AdmissionState = "resume", "absent"
		recovered, err := o.resumeCreationStreamFrame(resume)
		if err != nil || !bytes.Equal(recovered, wire) {
			t.Fatalf("same exact update unavailable after authoritative absence: %v", err)
		}
		if err := o.acknowledgeCreationStream(ack); err != nil {
			t.Fatal(err)
		}
		reopen()
		if err := o.acknowledgeCreationStream(ack); err == nil {
			t.Fatal("same acknowledgement advanced twice")
		}
		state := o.productCreations.state
		record := state.Seen[lifecycleFixtureCode]
		parentBytes, err := sourceCreationFrameBytes(lifecycleFixtureCode, record)
		if err != nil || !bytes.Equal(parentBytes, raw) || state.TrackedPending != nil || record.TrackedHead == nil ||
			record.TrackedHead.sourceTrackedProductRevisionHead != e.Current || record.TrackedHead.ack() != ack || state.Stream.Acked != 2 {
			t.Fatal("acknowledged head not durable or original creation bytes changed")
		}
		if ok, err := o.reserveTrackedProductRevision(true, lifecycleFixtureCode, changed); ok || err != nil {
			t.Fatal("already admitted exact observation was reserved again")
		}
		if ok, err := o.reserveTrackedProductRevision(true, lifecycleFixtureCode, later); !ok || err != nil ||
			o.productCreations.state.TrackedPending.Revision.Previous != e.Current ||
			o.productCreations.state.TrackedPending.Cursor != 3 {
			t.Fatalf("next update did not chain from acknowledged head: %v", err)
		}
		// A genuine creation can be captured while an update has an
		// unsettled cursor; it follows on the SAME stream, never overtakes
		// the update and does not inherit the tracked product head.
		const other = "000000998"
		nextAt := at.Add(5 * time.Second)
		next := makeSnapshot("Third safe title", 0, nextAt, map[string]interface{}{"Code": other, "Name": "Separate new product", "ALLANBAR": 1})
		observeCreationStreamFixture(t, o, cfg, next, nextAt)
		reopen()
		if record := o.productCreations.state.Seen[other]; record == nil || record.StreamSequence != 4 || record.TrackedHead != nil {
			t.Fatal("a mixed creation did not reserve the next exact cursor")
		}
		second := o.productCreations.state.TrackedPending
		framed, receiptOnly, err = o.nextCreationStreamFrame()
		if err != nil || receiptOnly || !bytes.Equal(framed, second.Frame) {
			t.Fatalf("creation overtook the outstanding update: %v", err)
		}
		if err := o.acknowledgeCreationStream(second.ack()); err != nil {
			t.Fatal(err)
		}
		reopen()
		framed, receiptOnly, err = o.nextCreationStreamFrame()
		var creation sourceCreationStreamFrame
		if err != nil || receiptOnly || json.Unmarshal(framed, &creation) != nil || creation.Type != "creation" || creation.Cursor != 4 ||
			creation.Original.EventID != sourceProductCreationID(cfg.Canonical.SourceID, "kala.db", other) {
			t.Fatal("ordinary creation did not follow its actual durable mixed cursor")
		}
	})
}
