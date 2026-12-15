package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
)

type testEstablishedTransport struct {
	offers, checks int
	result         establishedPriceReceipt
	err            error
}

func (m *testEstablishedTransport) Offer(_ context.Context, _ establishedPriceRequest) (establishedPriceReceipt, error) {
	m.offers++
	return m.result, m.err
}
func (m *testEstablishedTransport) Status(_ context.Context, _ establishedPriceRequest) (establishedPriceReceipt, error) {
	m.checks++
	return m.result, m.err
}

func TestEstablishedPriceLaneOldCreationCrashAndSuccess(t *testing.T) {
	max, creation := "999001001", "999001002"
	d := func(v string) string { return bareEstablishedPriceDigest(v) }
	head := establishedPriceHead{Owner: establishedPriceOwner{"patris-office", "kala.db", max, d("epoch"), 99001, 7, d("prior")}}
	journal := establishedPriceState{Schema: establishedPriceSchema, Heads: map[string]establishedPriceHead{max: head}}
	var sealed []byte
	persist := func(s establishedPriceState) error { var err error; sealed, err = json.Marshal(s); return err }
	transport := &testEstablishedTransport{err: errors.New("response lost")}
	lane := &establishedPriceLane{state: journal, persist: persist, transport: transport}
	weight, cost := pricingcatalog.Decimal("0.125"), pricingcatalog.Decimal("12.5")
	snapshot := canonical.Envelope{EventType: "snapshot", InputMode: canonical.InputModePatrisInputs, Source: canonical.Source{ID: "patris-office", Dataset: "kala.db"},
		Products: []canonical.Product{{ProductCode: creation, RecordHash: "sha256:" + d("unresolved head")}, {ProductCode: max, RecordHash: "sha256:" + d("corrected"), WeightGrams: &weight, ForeignPrice: &cost, ForeignCurrency: "CNY"}}}
	now := time.Now()
	if err := lane.capture(&snapshot, now); err != nil {
		t.Fatal(err)
	}
	if len(lane.state.Heads) != 1 || lane.state.Heads[max].Pending == nil {
		t.Fatal("unestablished creation acquired lane")
	}
	if err := lane.step(context.Background(), max); err == nil || transport.offers != 1 {
		t.Fatal("did not reserve and offer once")
	}
	var restarted establishedPriceState
	if err := json.Unmarshal(sealed, &restarted); err != nil {
		t.Fatal(err)
	}
	after := &establishedPriceLane{state: restarted, transport: transport, persist: persist}
	if err := after.step(context.Background(), max); err == nil || transport.checks != 1 || transport.offers != 1 {
		t.Fatal("lost response was offered again")
	}
	b := after.state.Heads[max].Work.Body
	if b.CanonicalInputHash != "5a0120e704a2093952fecc434fc1a1577ae72730d4727db8faa8fe7d0b5b2363" || b.RequestID != "6f9ef8b361734e34ec590d17933665dc0e118e7124e6d8551f561a263b3f905e" {
		t.Fatal("PHP receiver wire vector differs")
	}
	proofOwner := head.Owner
	proofOwner.Sequence = b.SourceSequence
	proofOwner.RecordHash = d("receiver effective typed facts")
	transport.err = nil
	transport.result = establishedPriceReceipt{"committed", true, d("wrong request"), d("effect"), proofOwner}
	if err := after.step(context.Background(), max); err == nil {
		t.Fatal("mismatched receipt accepted")
	}
	transport.result.RequestSHA256 = b.RequestID
	if err := after.step(context.Background(), max); err != nil {
		t.Fatal(err)
	}
	if after.state.Heads[max].Current.Weight != "0.125" || after.state.Heads[max].Work != nil {
		t.Fatal("exact receipt did not advance scoped facts")
	}
	if err := after.capture(&snapshot, now.Add(-time.Second)); err != nil || after.state.Heads[max].Pending != nil {
		t.Fatal("stale observation resurrected item")
	}
}
