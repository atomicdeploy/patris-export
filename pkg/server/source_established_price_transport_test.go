package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func establishedTestSeal(t *testing.T, k ed25519.PrivateKey, purpose string, v any) []byte {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	sig := ed25519.Sign(k, append([]byte(purpose+"\x00"), b...))
	r, e := json.Marshal(establishedPriceSigned{base64.RawURLEncoding.EncodeToString(b), base64.RawURLEncoding.EncodeToString(sig)})
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestEstablishedPriceTLSAndSignedEnrollment(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, wrong, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var origin string
	var offers, statuses int
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method != http.MethodPost || q.Header.Get("Authorization") != "Bearer test-owner-token" || q.Header.Get(updateout.ProductSyncSecretHeader) != "test-source-token" {
			t.Error("native credentials/target method unavailable")
			http.Error(w, "bad", 403)
			return
		}
		var body establishedPriceRequest
		if e := json.NewDecoder(q.Body).Decode(&body); e != nil {
			t.Error(e)
			http.Error(w, "bad", 400)
			return
		}
		v := establishedPriceWireReceipt{Purpose: establishedReceiptPurpose, State: "committed", Origin: origin, Generation: body.Generation, RequestID: body.RequestID, Code: body.Code, WooID: 99001, Sequence: body.SourceSequence, InputHash: bareEstablishedPriceDigest("owner effective"), EffectHash: bareEstablishedPriceDigest("atomic effect")}
		w.Header().Set("Content-Type", "application/json")
		switch q.URL.Path {
		case establishedEndpointPath:
			offers++
			_, _ = w.Write(establishedTestSeal(t, wrong, establishedReceiptPurpose, v))
		case establishedEndpointPath + "/status":
			statuses++
			_, _ = w.Write(establishedTestSeal(t, priv, establishedReceiptPurpose, v))
		default:
			t.Error("unexpected route")
			http.Error(w, "bad", 404)
		}
	}))
	defer ts.Close()
	origin = ts.URL
	var cfg appconfig.Config
	cfg.Server.Watch = true
	cfg.Canonical.Enabled = true
	cfg.Canonical.SourceID = "patris-office"
	cfg.Canonical.Pricing.Mode = pricingcatalog.ModeDigitalogic
	cfg.Canonical.Pricing.Digitalogic.BaseURL = origin
	cfg.Canonical.Pricing.Digitalogic.BearerTokenEnv = "TEST_ESTABLISHED_OWNER"
	cfg.SendUpdates = updateout.Config{Enabled: true, URL: origin + "/wp-json/digitalogic/patris/product-sync", Method: "POST", Format: "json", RequireContract: true, ProductSyncSecretEnv: "TEST_ESTABLISHED_SOURCE",
		CreationLink: &updateout.CreationLinkConfig{Enabled: true, SourceID: "patris-office", Dataset: "kala.db", ReceiverNamespace: "test-generation"}}
	t.Setenv("TEST_ESTABLISHED_OWNER", "test-owner-token")
	t.Setenv("TEST_ESTABLISHED_SOURCE", "test-source-token")
	t.Setenv("PATRIS_ESTABLISHED_PRICE_ENROLLMENT", "")
	t.Setenv("PATRIS_ESTABLISHED_PRICE_OWNER_PUBLIC_KEY", "")
	temp := t.TempDir()
	path := filepath.Join(temp, "outbox.json")
	getter := func() appconfig.Config { return cfg }
	clock := func() time.Time { return now }
	if lane, e := openEstablishedPriceLane(path, getter, clock); e != nil || lane != nil {
		t.Fatal("not dormant by default", e)
	}
	epath := filepath.Join(temp, "signed-owner.json")
	signer := filepath.Join(temp, "separate-source-signing-key")
	if e := os.WriteFile(signer, []byte(base64.RawURLEncoding.EncodeToString(wrong.Seed())), 0600); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATRIS_ESTABLISHED_PRICE_SOURCE_SIGNER_FILE", signer)
	t.Setenv("PATRIS_ESTABLISHED_PRICE_ENROLLMENT", epath)
	t.Setenv("PATRIS_ESTABLISHED_PRICE_OWNER_PUBLIC_KEY", base64.RawURLEncoding.EncodeToString(pub))
	o := establishedPriceOwner{"patris-office", "kala.db", "999001001", "test-generation", 99001, 7, bareEstablishedPriceDigest("owner input")}
	head := establishedPriceHead{Owner: o}
	enrollment := establishedPriceEnrollment{
		Purpose: establishedEnrollmentPurpose, Origin: origin, Destination: sourceDeliveryDestinationKey(cfg), SourceID: o.SourceID, Dataset: o.Dataset, Generation: o.Generation,
		NotBefore: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Heads: map[string]establishedPriceHead{o.Code: head},
	}
	if e := os.WriteFile(epath, establishedTestSeal(t, wrong, establishedEnrollmentPurpose, enrollment), 0600); e != nil {
		t.Fatal(e)
	}
	if lane, e := openEstablishedPriceLane(path, getter, clock); e == nil || lane != nil {
		t.Fatal("wrong owner signer enrolled")
	}
	if e := os.WriteFile(epath, establishedTestSeal(t, priv, establishedEnrollmentPurpose, enrollment), 0600); e != nil {
		t.Fatal(e)
	}
	lane, e := openEstablishedPriceLane(path, getter, clock)
	if e != nil {
		t.Fatal(e)
	}
	lane.transport.(*establishedPriceHTTP).client = ts.Client()
	head.Pending = &establishedPriceObservation{establishedPriceFacts{"CNY", "12.5", "0.125"}, "sha256:" + bareEstablishedPriceDigest("raw Patris")}
	lane.state.Heads[o.Code] = head
	if e := lane.step(context.Background(), o.Code); e == nil {
		t.Fatal("a forged receiver success was accepted")
	}
	restored, e := openEstablishedPriceLane(path, getter, clock)
	if e != nil {
		t.Fatal(e)
	}
	restored.transport.(*establishedPriceHTTP).client = ts.Client()
	if e := restored.step(context.Background(), o.Code); e != nil {
		t.Fatal(e)
	}
	final := restored.state.Heads[o.Code]
	if offers != 1 || statuses != 1 || final.Owner.Sequence != 8 || final.Current.Weight != "0.125" {
		t.Fatal("wrong same-SKU or crash recovery after actual TLS", offers, statuses)
	}
	now = now.Add(2 * time.Hour)
	if lane, e := openEstablishedPriceLane(path, getter, clock); e == nil || lane != nil {
		t.Fatal("expired owner proof used")
	}
}
