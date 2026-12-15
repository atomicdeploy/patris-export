package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestImmediateTLSExactReceipt(t *testing.T) {
	d := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	sel := immediateSelector{EventID: d("a"), Source: canonical.Source{ID: "fixture", Dataset: "kala.db", Revision: d("b")}, GeneratedAt: "2026-01-01T00:00:00Z", BaseRevision: d("c")}
	raw, _ := json.Marshal(struct {
		immediateSelector
		Type string `json:"event_type"`
	}{sel, "update"})
	sel.BodySHA = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	var paths []string
	peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if string(got) != string(raw) || r.Header.Get("X-Patris-Product-Sync-Secret") != "fixture-secret" {
			t.Error("wrong authenticated wire")
		}
		paths = append(paths, r.URL.Path)
		reply := immediateReceipt{Schema: "digitalogic.patris-immediate-receipt.v1", immediateSelector: sel, Effect: d("d"), Status: "applied"}
		if r.URL.Path == immediatePath {
			reply.BaseRevision = d("e")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": reply})
	}))
	defer peer.Close()
	client, e := newImmediateTransport(peer.URL+"/wp-json/digitalogic/patris/product-sync", "fixture-secret")
	if e != nil {
		t.Fatal(e)
	}
	client.client.Transport = peer.Client().Transport // pinned fixture's trusted certificate, no insecure mode
	if _, e = client.exchange(context.Background(), raw, sel, false); e == nil {
		t.Fatal("mismatched receipt accepted")
	}
	if receipt, e := client.exchange(context.Background(), raw, sel, true); e != nil || receipt.Effect != d("d") {
		t.Fatal("exact receipt rejected", e)
	}
	if len(paths) != 2 || paths[1] != immediatePath+"/receipt" {
		t.Fatal(paths)
	}
}
