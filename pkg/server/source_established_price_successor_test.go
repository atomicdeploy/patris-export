package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestEstablishedPriceSuccessorWithSeparateSourceProof(t *testing.T) {
	ownerPub, ownerKey, _ := ed25519.GenerateKey(rand.Reader)
	sourcePub, sourceKey, _ := ed25519.GenerateKey(rand.Reader)
	now := time.Now().UTC()
	var origin string
	var offers, checks int
	var envelope string
	var ready atomic.Bool
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		raw, e := io.ReadAll(io.LimitReader(q.Body, 65537))
		if e != nil {
			t.Error(e)
			http.Error(w, "bad", 400)
			return
		}
		var v establishedPriceSuccessor
		if e = establishedSignedOpen(raw, sourcePub, establishedSuccessorPurpose, &v); e != nil || q.Header.Get("Authorization") != "Bearer test-owner-token" || q.Header.Get(updateout.ProductSyncSecretHeader) != "test-source-token" || q.Method != "POST" {
			t.Error("not admitted")
			http.Error(w, "bad", 403)
			return
		}
		if fixture := os.Getenv("PATRIS_SUCCESSOR_PHP_FIXTURE"); fixture != "" {
			cmd := exec.Command("php", "-r", `define('ABSPATH','/var/www/wp/'); require '/var/www/wp/wp-content/plugins/digitalogic-wp/includes/class-product-sync-receiver.php'; require $argv[1]; $v=Digitalogic_Established_Successor::intent(stream_get_contents(STDIN),hex2bin($argv[2])); echo json_encode($v);`, fixture, hex.EncodeToString(sourcePub))
			cmd.Stdin = bytes.NewReader(raw)
			out, e := cmd.Output()
			var cross establishedPriceSuccessor
			if e != nil || json.Unmarshal(out, &cross) != nil || cross != v {
				t.Error("official PHP successor signed intent decoder rejects Go wire", e)
				http.Error(w, "bad", 400)
				return
			}
		}
		switch q.URL.Path {
		case establishedEndpointPath + "/successor":
			offers++
			envelope = string(raw)
		case establishedEndpointPath + "/successor/status":
			checks++
			if envelope != string(raw) {
				t.Error("wrong status selector")
			}
		default:
			t.Error("wrong successor endpoint")
			http.Error(w, "bad", 404)
			return
		}
		a := establishedPriceSuccessorReceipt{Purpose: establishedSuccessorReceiptPurpose, State: "admitted", Origin: origin, Generation: v.Generation, Code: v.Code, WooID: 99001, Sequence: v.Sequence, FastRequestID: v.FastRequestID, OrdinaryEventID: v.OrdinaryEventID, OrdinaryRevision: v.OrdinaryRevision}
		if ready.Load() {
			a.State = "rebased"
			a.ProjectedRecordHash = "sha256:" + bareEstablishedPriceDigest("owner DB projection")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(establishedTestSeal(t, ownerKey, establishedSuccessorReceiptPurpose, a))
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
	o := establishedPriceOwner{"patris-office", "kala.db", "999001001", "test-generation", 99001, 8, bareEstablishedPriceDigest("owner typed facts")}
	baseline := o
	baseline.Sequence--
	active := establishedPriceHead{Owner: o, LastFastRequest: bareEstablishedPriceDigest("fast write"), Current: establishedPriceFacts{"CNY", "12.5", "0.125"}}
	scope := establishedPriceEnrollment{Purpose: establishedEnrollmentPurpose, Origin: origin, Destination: sourceDeliveryDestinationKey(cfg), SourceID: o.SourceID, Dataset: o.Dataset, Generation: o.Generation,
		NotBefore: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), Heads: map[string]establishedPriceHead{o.Code: {Owner: baseline}}}
	tsrc := &establishedPriceHTTP{base: origin, key: ownerPub, sourceKey: sourceKey, scope: scope, cfg: func() appconfig.Config { return cfg }, now: func() time.Time { return now }, client: ts.Client()}
	rowWeight, rowCost := pricingcatalog.Decimal("0.125"), pricingcatalog.Decimal("12.5")
	pay := canonical.Envelope{EventID: "sha256:" + bareEstablishedPriceDigest("new authored ordinary event"), Source: canonical.Source{ID: o.SourceID, Dataset: o.Dataset, Revision: "sha256:" + bareEstablishedPriceDigest("catalog revision")}, InputMode: canonical.InputModePatrisInputs,
		Products: []canonical.Product{{ProductCode: o.Code, WeightGrams: &rowWeight, ForeignPrice: &rowCost, ForeignCurrency: "CNY", RecordHash: "sha256:" + bareEstablishedPriceDigest("raw Patris row")}}}
	st := establishedPriceState{Schema: establishedPriceSchema, Heads: map[string]establishedPriceHead{o.Code: active}}
	var last []byte
	persist := func(next establishedPriceState) error { var e error; last, e = json.Marshal(next); return e }
	lane := &establishedPriceLane{state: st, transport: tsrc, persist: persist}
	unrelated := pay
	unrelated.Products = nil
	if err := lane.stageSuccessors(&unrelated); err != nil || !lane.ordinarySuccessorReady(&unrelated) || lane.state.Heads[o.Code].Successor != nil {
		t.Fatal("unrelated package clobbered overlap")
	}
	if err := lane.stageSuccessors(&pay); err != nil || lane.ordinarySuccessorReady(&pay) {
		t.Fatal("same SKU moved before signed admission", err)
	}
	if used, err := lane.stepSuccessor(context.Background(), o.Code); err != nil || !used || !lane.ordinarySuccessorReady(&pay) || lane.state.Heads[o.Code].SuccessorReceipt != nil {
		t.Fatal("signed admission not honored or confused with commit", err)
	}
	other := pay
	other.EventID = "sha256:" + bareEstablishedPriceDigest("older event")
	if lane.ordinarySuccessorReady(&other) {
		t.Fatal("old carrier reused new admission")
	}
	var restart establishedPriceState
	if err := json.Unmarshal(last, &restart); err != nil {
		t.Fatal(err)
	}
	restored := &establishedPriceLane{state: restart, transport: tsrc, persist: persist}
	ready.Store(true)
	if used, err := restored.stepSuccessor(context.Background(), o.Code); err != nil || !used || offers != 1 || checks != 1 {
		t.Fatal("restart did not query same proven side effect", err)
	}
	h := restored.state.Heads[o.Code]
	if h.Successor != nil || h.SuccessorReceipt == nil || h.RebasedRequestID != h.LastFastRequest || h.Owner != o {
		t.Fatal("native source identity drift")
	}
}
