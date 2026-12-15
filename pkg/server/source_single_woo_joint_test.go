package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"testing"
)

func TestImmediateJointNative(t *testing.T) {
	path := os.Getenv("PATRIS_IMMEDIATE_TLS_FIXTURE")
	if path == "" {
		t.Skip("no isolated native fixture")
	}
	b, e := os.ReadFile(path)
	var p struct {
		URL    string          `json:"url"`
		CA     string          `json:"ca_file"`
		Secret string          `json:"source_secret"`
		Action string          `json:"action"`
		Body   json.RawMessage `json:"body"`
	}
	if e != nil || json.Unmarshal(b, &p) != nil {
		t.Fatal("invalid fixture")
	}
	u, e := url.Parse(p.URL)
	if e != nil || !protectedCreationLinkHTTPS(u) || u.Hostname() != "127.0.0.1" || u.Path != "" || u.Port() == "" {
		t.Fatal("not loopback HTTPS")
	}
	cert, e := os.ReadFile(p.CA)
	roots := x509.NewCertPool()
	if e != nil || !roots.AppendCertsFromPEM(cert) {
		t.Fatal("fixture CA invalid")
	}
	tr, e := newImmediateTransport(p.URL+"/wp-json/digitalogic/patris/product-sync", p.Secret)
	if e != nil {
		t.Fatal(e)
	}
	tr.client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	var sel immediateSelector
	if json.Unmarshal(p.Body, &sel) != nil {
		t.Fatal("fixture body invalid")
	}
	sel.BodySHA = fmt.Sprintf("sha256:%x", sha256.Sum256(p.Body))
	switch p.Action {
	case "capability":
		e = tr.checkCapability(context.Background(), sel.Source)
	case "offer", "status":
		_, e = tr.exchange(context.Background(), p.Body, sel, p.Action == "status")
	default:
		t.Fatal("bad fixture action")
	}
	if e != nil {
		t.Fatal("native response not verified")
	}
	t.Log("verified", p.Action)
}
