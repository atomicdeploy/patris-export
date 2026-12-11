package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

func creationStaffFixtureSnapshot(t *testing.T, source string, at time.Time, categoryName, serial string) *canonical.Envelope {
	t.Helper()
	cfg := canonical.DefaultConfig()
	cfg.SourceID = source
	_, snapshot, err := canonical.TransformContext(context.Background(), []map[string]interface{}{
		{"Code": "100001987", "ALLANBAR": 1},
		{"Code": "000", "name": categoryName},
		{"Code": lifecycleFixtureCode, "name": "برد نمونه", "unit": "عدد", "weight_grams": "12.5",
			"serial": serial, "location": "fixture-private-shelf", "ALLANBAR": 875, "FOROSH": 192837},
	}, "kala.db", cfg, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Categories) != 1 || snapshot.Categories[0].CategoryCode != "000" {
		t.Fatal("fixture did not produce the expected canonical category")
	}
	return snapshot
}

func TestCreationStreamPrivateFirstFacts(t *testing.T) {
	for _, telegram := range []bool{false, true} {
		name := "notifications-off"
		if telegram {
			name = "telegram-opt-in"
		}
		t.Run(name, func(t *testing.T) {
			s, path, _, baseline, start := creationStreamFixture(t)
			cfg := s.Config()
			cfg.SendUpdates.LifecycleStream.NotifyTelegram = telegram
			if err := s.config.Replace(cfg); err != nil {
				t.Fatal(err)
			}
			outbox, err := newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			s.sourceDeliveryOutbox = outbox
			observeCreationStreamFixture(t, outbox, cfg, baseline, start)
			h := httptest.NewServer(http.HandlerFunc(s.handleWebSocket))
			defer h.Close()
			conn := creationStreamTestDial(t, "ws"+strings.TrimPrefix(h.URL, "http")+"/ws",
				http.Header{"Authorization": {"Bearer " + streamTestToken}}, http.StatusSwitchingProtocols)
			if hello := subscribeCreationStreamFixture(t, conn, baseline.Source.ID); hello.Cursor != 0 {
				t.Fatal("fixture baseline generated work")
			}
			first := creationStaffFixtureSnapshot(t, baseline.Source.ID, start.Add(time.Second), "بردهای آزمایشی", "SN-۰۰۷")
			observeCreationStreamFixture(t, outbox, cfg, first, start.Add(time.Second))
			raw := readCreationStreamFixture(t, conn)
			waitCreationStreamClosed(t, conn, outbox)
			var offer sourceCreationStreamFrame
			var event sourceLifecycleEvent
			if json.Unmarshal(raw, &offer) != nil || offer.Product == nil || json.Unmarshal(offer.Original.EventBytes, &event) != nil ||
				!creationStreamChannelsMatch(event.Channels, telegram) || offer.Capture.SnapshotID != first.EventID ||
				offer.Original.EventID != lifecycleFixtureID || offer.Original.EventSHA256 != lifecycleHash(offer.Original.EventBytes) ||
				offer.Product.Title != "برد نمونه" || offer.Product.Unit != "عدد" ||
				offer.Product.Weight == nil || offer.Product.Weight.Value != "12.5" {
				t.Fatalf("bad stream projection: %s", raw)
			}
			record := outbox.productCreations.state.Seen[lifecycleFixtureCode]
			row, exact := record.Witness.privateFirstRecord(lifecycleFixtureCode)
			if !exact || row.Location != "fixture-private-shelf" || record.Witness.RecordHash != offer.RecordHash {
				t.Fatal("fixture did not retain the exact private row")
			}
			for _, excluded := range []string{"fixture-private-shelf", `"category_record_hash"`, `"location"`, `"stock"`, `"sale_price_source"`} {
				if bytes.Contains(raw, []byte(excluded)) {
					t.Fatalf("private data leaked to the stream: %s", excluded)
				}
			}
			// This is the unchanged input of WordPress's native witness packet.
			public := record.Witness.PublicFactsJSON
			if public != `{"title":"برد نمونه","unit":"عدد","weight":{"value":"12.5","unit":"g"}}` {
				t.Fatalf("public facts changed: %s", public)
			}
			if !telegram {
				if offer.Product.CategoryCode != "" || offer.Product.CategoryName != "" || offer.Product.Serial != "" ||
					record.Witness.StaffFactsJSON != "" || record.Witness.StaffFactsSHA != "" {
					t.Fatal("non-notifying enrollment acquired staff-only facts")
				}
				return
			}
			if offer.Product.CategoryCode != "000" || offer.Product.CategoryName != "بردهای آزمایشی" || offer.Product.Serial != "SN-۰۰۷" {
				t.Fatalf("missing first-observed staff facts: %s", raw)
			}
			staff, valid := record.Witness.streamStaffFacts()
			if !valid || staff.CategoryRecordHash != first.Categories[0].RecordHash {
				t.Fatal("the captured category name lost its source hash")
			}
			changed := creationStaffFixtureSnapshot(t, baseline.Source.ID, start.Add(2*time.Second), "دستهٔ بعدی", "SN-999")
			observeCreationStreamFixture(t, outbox, cfg, changed, start.Add(2*time.Second))
			restarted, err := newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			proof := sourceCreationStreamAck{sourceCreationStreamSchema, "resume", offer.Cursor, offer.Original.EventID,
				offer.Original.EventSHA256, lifecycleHash(raw), "absent"}
			again, err := restarted.resumeCreationStreamFrame(proof)
			if err != nil || !bytes.Equal(again, raw) || restarted.productCreations.state.Stream.Tail != 1 {
				t.Fatalf("edit/restart changed the original reserved frame or created a new event: %v", err)
			}
			mismatched := *restarted.productCreations.state.Seen[lifecycleFixtureCode]
			mismatchedWitness := *mismatched.Witness
			mismatched.Witness = &mismatchedWitness
			mismatchedWitness.StaffFactsJSON = strings.Replace(mismatchedWitness.StaffFactsJSON, "SN-۰۰۷", "SN-999", 1)
			mismatchedWitness.StaffFactsSHA = "sha256:" + lifecycleHash([]byte(mismatchedWitness.StaffFactsJSON))
			if _, err := sourceCreationFrameBytes(lifecycleFixtureCode, &mismatched); err == nil {
				t.Fatal("a valid staff projection hash replaced the exact first-row serial")
			}
			// A receipt originally reserved before this optional extension can
			// still be resumed byte-for-byte, even if it has a sealed raw row.
			old := restarted.productCreations.state.Seen[lifecycleFixtureCode]
			old.Witness.StaffFactsJSON, old.Witness.StaffFactsSHA = "", ""
			oldWire := append(bytes.Clone(raw[:bytes.Index(raw, []byte(`"product":`))]), []byte(`"product":`+public+`}`)...)
			state := restarted.productCreations.state
			state.Stream.OfferedFrameSHA = lifecycleHash(oldWire)
			if err := restarted.productCreations.persist(state); err != nil {
				t.Fatal(err)
			}
			restarted, err = newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			proof.FrameSHA = lifecycleHash(oldWire)
			if prior, err := restarted.resumeCreationStreamFrame(proof); err != nil || !bytes.Equal(prior, oldWire) {
				t.Fatalf("legacy offer was enriched or reserialized: %v", err)
			}
			// Cross-language fixture: exact synthetic bytes obtained from the
			// authenticated local WebSocket, not a reconstruction of the event.
			var golden struct {
				SHA256 string `json:"frame_sha256"`
				Frame  []byte `json:"frame_base64"`
			}
			data, err := os.ReadFile("testdata/creation-stream-private-facts.json")
			if err != nil || json.Unmarshal(data, &golden) != nil ||
				lifecycleHash(raw) != golden.SHA256 || !bytes.Equal(raw, golden.Frame) {
				t.Fatalf("private stream golden mismatch: sha256=%s base64=%s", lifecycleHash(raw), base64.StdEncoding.EncodeToString(raw))
			}
		})
	}
}

func TestCreationStreamStaffFactOmissionAndIntegrity(t *testing.T) {
	snapshot := creationStaffFixtureSnapshot(t, "fixture-office", time.Unix(1, 0), "بردهای آزمایشی", lifecycleFixtureCode)
	var row canonical.Product
	for _, product := range snapshot.Products {
		if product.ProductCode == lifecycleFixtureCode {
			row = product
		}
	}
	verified := snapshot.Categories[0]
	changed := verified
	changed.Name = "a name not covered by its record hash"
	for _, test := range []struct {
		name       string
		categories []canonical.Category
	}{
		{"missing category", nil},
		{"duplicate category", []canonical.Category{verified, verified}},
		{"wrong category hash", []canonical.Category{changed}},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := sourceCreationWitness{GeneratedAt: snapshot.GeneratedAt, RecordHash: row.RecordHash}
			w.sealPrivateFirstRecord(&row)
			w.sealStreamStaffFacts(&row, indexFirstCaptureCategories(test.categories)[row.CategoryCode])
			facts, valid := w.streamStaffFacts()
			if !w.valid() || !valid || facts.CategoryCode != "000" || facts.CategoryName != "" ||
				facts.CategoryRecordHash != "" || facts.Serial != "" {
				t.Fatalf("unsupported category name or code-as-serial was captured: %+v", facts)
			}
			w.StaffFactsJSON = strings.Replace(w.StaffFactsJSON, "000", "001", 1)
			if w.valid() {
				t.Fatal("mutated facts passed retained integrity validation")
			}
		})
	}
	for _, invalid := range []string{" ", "unknown", " N/A ", "ندارد", "۰۰۰", lifecycleFixtureCode, "line\nfeed",
		"<html>", string([]byte{0xff}), strings.Repeat("ب", 129)} {
		if validRecordedCreationSerial(invalid, lifecycleFixtureCode) {
			t.Fatalf("invalid serial accepted: %q", invalid)
		}
	}
	if !validRecordedCreationSerial(strings.Repeat("ب", 128), lifecycleFixtureCode) {
		t.Fatal("valid non-ASCII serial rejected at its codepoint limit")
	}
}
