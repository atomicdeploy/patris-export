package server

// The caller supplies already-canonical field values from a scoped Patris
// observation, never from untrusted API input. Nil means the field did not
// change; the opaque string preserves the exact decimal/null wire spelling.
type immediateFacts struct {
	Stock        string
	PurchaseCost string
}
type immediateIntent struct {
	Stock           *string
	PurchaseCost    *string
	StockGeneration uint64
	CostGeneration  uint64
}

// mergeImmediateIntent only edits the pending side; it has no access to the
// in-flight operation or its body/event identity.
func mergeImmediateIntent(pending map[string]immediateIntent, sku string, incoming immediateIntent, acknowledged immediateFacts, inFlight bool) map[string]immediateIntent {
	out := make(map[string]immediateIntent, len(pending)+1)
	clone := func(v *string) *string {
		if v == nil {
			return nil
		}
		c := *v
		return &c
	}
	for k, v := range pending {
		out[k] = immediateIntent{Stock: clone(v.Stock), PurchaseCost: clone(v.PurchaseCost), StockGeneration: v.StockGeneration, CostGeneration: v.CostGeneration}
	}
	old := out[sku]
	if incoming.Stock != nil {
		if old.Stock == nil || *old.Stock != *incoming.Stock {
			old.Stock = clone(incoming.Stock)
			old.StockGeneration++
		}
	}
	if incoming.PurchaseCost != nil {
		if old.PurchaseCost == nil || *old.PurchaseCost != *incoming.PurchaseCost {
			old.PurchaseCost = clone(incoming.PurchaseCost)
			old.CostGeneration++
		}
	}
	// During an in-flight offer an apparent revert to the old acknowledged
	// base is still a pending intent. Prune after exact receipt installs the
	// new base, not before.
	if !inFlight {
		if old.Stock != nil && *old.Stock == acknowledged.Stock {
			old.Stock = nil
		}
		if old.PurchaseCost != nil && *old.PurchaseCost == acknowledged.PurchaseCost {
			old.PurchaseCost = nil
		}
	}
	if old.Stock == nil && old.PurchaseCost == nil {
		delete(out, sku)
	} else {
		out[sku] = old
	}
	return out
}
