package canonical

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
)

// ImmediateFacts contains complete, canonical absolute stock and cost tuples.
// A nil tuple is deliberately left at the acknowledged parent's value.
type ImmediateFacts struct {
	Stock []json.RawMessage
	Cost  []json.RawMessage
}

func ProjectImmediateUpdate(parent *Envelope, pending map[string]ImmediateFacts, observed time.Time) (*Envelope, error) {
	delta, _, err := ProjectImmediateUpdateAndTarget(parent, pending, observed)
	return delta, err
}

func ProjectImmediateUpdateAndTarget(parent *Envelope, pending map[string]ImmediateFacts, observed time.Time) (*Envelope, *Envelope, error) {
	if ValidateEnvelopeIdentity(parent) != nil || len(pending) == 0 || len(pending) > 8 || parent.InputMode != InputModePatrisInputs {
		return nil, nil, fmt.Errorf("invalid immediate parent or scope")
	}
	prev, e := time.Parse(time.RFC3339Nano, parent.GeneratedAt)
	if e != nil || !observed.After(prev) {
		return nil, nil, fmt.Errorf("invalid immediate observation order")
	}
	rows := cloneProducts(parent.Products)
	affected := make([]map[string]any, 0, len(pending))
	matched := 0
	for i, row := range rows {
		facts, ok := pending[row.ProductCode]
		if !ok {
			continue
		}
		matched++
		if (facts.Stock != nil && len(facts.Stock) != 2) || (facts.Cost != nil && len(facts.Cost) != 2) {
			return nil, nil, fmt.Errorf("invalid immediate fact tuple")
		}
		b, e := json.Marshal(row)
		if e != nil {
			return nil, nil, e
		}
		fields := map[string]json.RawMessage{}
		if e = json.Unmarshal(b, &fields); e != nil {
			return nil, nil, e
		}
		if facts.Stock != nil {
			fields["total_stock"], fields["warehouse_stock"] = facts.Stock[0], facts.Stock[1]
		}
		if facts.Cost != nil {
			fields["foreign_price"], fields["purchase_price_source"] = facts.Cost[0], facts.Cost[1]
		}
		b, e = json.Marshal(fields)
		if e != nil {
			return nil, nil, e
		}
		if e = json.Unmarshal(b, &row); e != nil {
			return nil, nil, e
		}
		row.RecordHash = recordHash(row)
		if e = validateProductIdentity(row, i); e != nil {
			return nil, nil, e
		}
		if row.RecordHash == rows[i].RecordHash {
			continue
		}
		rows[i] = row
		affected = append(affected, map[string]any{"product_code": row.ProductCode})
	}
	if matched != len(pending) || len(affected) == 0 {
		return nil, nil, fmt.Errorf("unknown SKU or no-op immediate update")
	}
	target := NewCatalogEnvelope(rows, parent.Categories, parent.ExcludedCodes, parent.Source.Dataset, parent.Source.ID, observed, parent.QuarantinedCodes...)
	target.InputMode, target.LocalCurrency, target.FormulaID = parent.InputMode, parent.LocalCurrency, parent.FormulaID
	delta := ChangeEnvelope(target, &recorddiff.ChangeSet{KeyField: "product_code", Added: affected})
	target.EventID = eventID(target)
	bound, err := BindImmediateBase(delta, parent.Source.Revision)
	if err != nil {
		return nil, nil, err
	}
	if err = ValidateEnvelopeIdentity(target); err != nil {
		return nil, nil, err
	}
	return bound, target, nil
}
