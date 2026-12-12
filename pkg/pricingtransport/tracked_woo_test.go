package pricingtransport

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

func testTrackedWooSeal(t *testing.T) ([]byte, TrackedWooIdentity) {
	t.Helper()
	update := strings.Repeat("a", 64)
	catalog := "sha256:" + strings.Repeat("b", 64)
	payload := []byte(`{"schema":"patris.tracked-woo-crosswalk.v1","update":{"event_id":"` + update +
		`"},"catalog":{"event_id":"` + catalog + `"}}`)
	// Escapes and whitespace in the existing input must be transported
	// literally. A new producer seal uses compact JSON and adds no newline.
	raw := []byte(`{ "schema":"patris.tracked-woo-crosswalk-admission.v1", "payload_base64":"` +
		base64.StdEncoding.EncodeToString(payload) + `","hmac_sha256":"` + strings.Repeat("c", 64) + `" }` + "\n")
	id, err := TrackedWooIdentityForSeal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if id.CatalogEventID != catalog || id.UpdateEventID != update || id.CrosswalkSHA != shaTrackedWoo(raw) ||
		id.CrosswalkSHA == shaTrackedWoo(bytes.TrimSpace(raw)) {
		t.Fatal("selector changed sealed bytes or event identity")
	}
	return raw, id
}

func TestTrackedWooCommandsExactTLSAndClosedStates(t *testing.T) {
	seal, identity := testTrackedWooSeal(t)
	wantStates := []string{"queued", "duplicate", "not_found", "recorded"}
	var calls atomic.Int32
	client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-Patris-Product-Sync-Secret") != "test-secret" ||
			r.Header.Get("X-Patris-Source-ID") != "source" || r.Header.Get("X-Patris-Source-Dataset") != "kala" {
			t.Error("existing dual-auth scope missing")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := (&websocket.Upgrader{Subprotocols: []string{Subprotocol}}).Upgrade(w, r, nil)
		if err != nil {
			t.Error("could not upgrade fixture")
			return
		}
		defer conn.Close()
		if conn.Subprotocol() != Subprotocol {
			t.Error("wrong command protocol")
		}
		for {
			var request struct {
				ID, Command string
				Data        json.RawMessage
			}
			if conn.ReadJSON(&request) != nil {
				return
			}
			i := int(calls.Add(1)) - 1
			if i >= len(wantStates) {
				t.Error("unexpected command")
				return
			}
			args := trackedObject(request.Data)
			if i < 2 {
				if request.Command != trackedWooStageCommand || len(args) != 1 || trackedString(args, "json") != string(seal) {
					t.Error("write did not preserve the exact sealed JSON")
				}
			} else if request.Command != trackedWooStatusCommand || len(args) != 4 ||
				trackedString(args, "candidate_id") != identity.CandidateID || trackedString(args, "update_event_id") != identity.UpdateEventID ||
				trackedString(args, "catalog_event_id") != identity.CatalogEventID || trackedString(args, "crosswalk_sha256") != identity.CrosswalkSHA {
				t.Error("status did not use only the exact selector")
			}
			_ = conn.WriteJSON(map[string]any{"id": request.ID, "event": "response", "command": request.Command, "success": true,
				"data": TrackedWooCustody{TrackedWooCustodySchema, wantStates[i], identity}})
		}
	})
	for i, want := range wantStates {
		var got TrackedWooCustody
		var err error
		if i < 2 {
			got, err = client.StageTrackedWoo(t.Context(), seal)
		} else {
			got, err = client.TrackedWooStatus(t.Context(), identity)
		}
		if err != nil || got != (TrackedWooCustody{TrackedWooCustodySchema, want, identity}) {
			t.Fatalf("receipt %d not accepted: %v", i, err)
		}
	}
	if calls.Load() != 4 {
		t.Fatal("more than one command per invocation")
	}
}

func TestTrackedWooRejectsWrongReceiptsAndSeals(t *testing.T) {
	seal, id := testTrackedWooSeal(t)
	for _, invalid := range [][]byte{nil, append(append([]byte(nil), seal...), byte(0xff)),
		append(append([]byte(nil), seal...), []byte("{}")...), bytes.Repeat([]byte(" "), MaxTrackedWooSealBytes+1)} {
		if _, err := TrackedWooIdentityForSeal(invalid); err == nil {
			t.Fatal("invalid seal acquired a selector")
		}
	}
	raw, _ := json.Marshal(TrackedWooCustody{TrackedWooCustodySchema, "queued", id})
	for _, test := range []struct {
		raw   string
		stage bool
	}{
		{string(raw), false},
		{strings.Replace(string(raw), "queued", "not_found", 1), true},
		{strings.Replace(string(raw), id.CrosswalkSHA, strings.Repeat("d", 64), 1), true},
		{strings.Replace(string(raw), id.CatalogEventID, id.CatalogEventID[7:], 1), true},
		{`{"stat\u0065":"queued",` + string(raw[1:]), true},
		{`{"provider_confirmed":true,` + string(raw[1:]), true},
	} {
		_, err := decodeTrackedWooCustody([]byte(test.raw), id, test.stage)
		var closed *Error
		if !errors.As(err, &closed) || closed.Code != "tracked_woo_receipt_invalid" || closed.OutcomeUnknown != test.stage {
			t.Error("invalid receipt did not fail closed")
		}
	}
}

func TestTrackedWooLostOrAmbiguousWriteNeverRetries(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		name := "lost"
		if ambiguous {
			name = "duplicate_root"
		}
		t.Run(name, func(t *testing.T) {
			seal, id := testTrackedWooSeal(t)
			var calls atomic.Int32
			client, _ := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{Subprotocols: []string{Subprotocol}}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				var request struct{ ID, Command string }
				if conn.ReadJSON(&request) != nil {
					return
				}
				calls.Add(1)
				if ambiguous {
					raw, _ := json.Marshal(map[string]any{"id": request.ID, "command": request.Command, "event": "response", "success": true,
						"data": TrackedWooCustody{TrackedWooCustodySchema, "queued", id}})
					_ = conn.WriteMessage(websocket.TextMessage, append([]byte(`{"data":{},`), raw[1:]...))
				}
			})
			_, err := client.StageTrackedWoo(t.Context(), seal)
			var closed *Error
			if !errors.As(err, &closed) || !closed.OutcomeUnknown || calls.Load() != 1 {
				t.Fatal("ambiguous write did not retain one attempt")
			}
		})
	}
}
