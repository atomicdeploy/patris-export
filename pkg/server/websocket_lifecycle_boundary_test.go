package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestWebSocketProductCreationRequestDoesNotFallBackToViewer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.json")
	if err := os.WriteFile(path, []byte(`{"000001234":{"Code":"000001234","Name":"fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	h := httptest.NewServer(s.router)
	defer h.Close()
	url := "ws" + strings.TrimPrefix(h.URL, "http") + "/ws"
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	for _, tc := range []struct {
		name   string
		offers []string
	}{
		{"lifecycle only", []string{"patris.lifecycle"}},
		{"comma-separated fallback", []string{"other,  patris.lifecycle"}},
		{"repeated header", []string{"other", "patris.lifecycle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make(http.Header)
			for _, offer := range tc.offers {
				header.Add("Sec-WebSocket-Protocol", offer)
			}
			conn, response, err := dialer.Dial(url, header)
			if conn != nil {
				conn.Close()
				t.Fatal("lifecycle attempt upgraded to a viewer connection")
			}
			if err == nil || response == nil {
				t.Fatalf("expected a typed HTTP handshake rejection, got %v", err)
			}
			defer response.Body.Close()
			var body map[string]string
			if response.StatusCode != http.StatusServiceUnavailable || response.Header.Get("Cache-Control") != "no-store" ||
				json.NewDecoder(response.Body).Decode(&body) != nil || len(body) != 1 || body["error"] != "product_creation_stream_unavailable" {
				t.Fatalf("unexpected rejection: status=%d body=%v", response.StatusCode, body)
			}
			s.wsClientsMu.RLock()
			viewerClients := len(s.wsClients)
			s.wsClientsMu.RUnlock()
			if viewerClients != 0 {
				t.Fatalf("rejected lifecycle request registered %d viewer clients", viewerClients)
			}
		})
	}

	metadata := httptest.NewRecorder()
	s.router.ServeHTTP(metadata, httptest.NewRequest(http.MethodGet, "/api/app", nil))
	var app struct {
		Capabilities map[string]bool `json:"capabilities"`
	}
	if metadata.Code != http.StatusOK || json.Unmarshal(metadata.Body.Bytes(), &app) != nil {
		t.Fatal("cannot read app capability discovery")
	}
	if enabled, known := app.Capabilities["websocket_product_creation"]; !known || enabled || !app.Capabilities["websocket_viewer"] {
		t.Fatalf("unexpected WebSocket discovery: %v", app.Capabilities)
	}

	// A reconnect still gets a normal viewer baseline, not a lifecycle frame.
	for range 2 {
		viewer, _, err := dialer.Dial(url, nil)
		if err != nil {
			t.Fatalf("legacy viewer dial: %v", err)
		}
		_ = viewer.SetReadDeadline(time.Now().Add(3 * time.Second))
		var initial struct {
			Type  string           `json:"type"`
			Added []map[string]any `json:"added"`
		}
		err = viewer.ReadJSON(&initial)
		viewer.Close()
		if err != nil || initial.Type != "initial" || len(initial.Added) != 1 || initial.Added[0]["Code"] != "000001234" {
			t.Fatalf("legacy viewer initial snapshot changed: %+v, %v", initial, err)
		}
	}
}
