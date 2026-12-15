package server

import (
	"encoding/json"
	"testing"
)

func TestImmediateCoalesceSeparatesSKUsAndInflightRevert(t *testing.T) {
	v := func(s string) *string { return &s }
	base := immediateFacts{Stock: "1", PurchaseCost: "20.5"}
	p := mergeImmediateIntent(nil, "A", immediateIntent{Stock: v("2")}, base, false)
	p = mergeImmediateIntent(p, "B", immediateIntent{Stock: v("9")}, base, false)
	p = mergeImmediateIntent(p, "A", immediateIntent{PurchaseCost: v("21")}, base, false)
	p = mergeImmediateIntent(p, "A", immediateIntent{Stock: v("3")}, base, false)
	if len(p) != 2 || *p["A"].Stock != "3" || *p["A"].PurchaseCost != "21" || *p["B"].Stock != "9" {
		t.Fatal("coalescing lost a field/SKU")
	}
	p = mergeImmediateIntent(p, "A", immediateIntent{Stock: v("1")}, base, true)
	raw, e := json.Marshal(p)
	var restart map[string]immediateIntent
	if e != nil || json.Unmarshal(raw, &restart) != nil || *restart["A"].Stock != "1" {
		t.Fatal("pending revert lost behind inflight")
	}
	p = mergeImmediateIntent(restart, "A", immediateIntent{}, immediateFacts{Stock: "3", PurchaseCost: "21"}, false)
	if *p["A"].Stock != "1" || p["A"].PurchaseCost != nil || *p["B"].Stock != "9" {
		t.Fatal("receipt rebase shed unrelated data")
	}
	p = mergeImmediateIntent(p, "A", immediateIntent{}, base, false)
	if _, ok := p["A"]; ok {
		t.Fatal("net no-op not removed")
	}
}
