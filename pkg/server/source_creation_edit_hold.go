package server

import (
	"encoding/json"
	"slices"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const sourcePrivateFirstRowMaxBytes = 64 << 10

// Keep first row evidence inside the existing private V4 custody. It is not a
// lifecycle wire field, never an admissible replacement for the current row,
// and is not stored for non-native or pre-existing journals.
func (w *sourceCreationWitness) sealPrivateFirstRecord(original *canonical.Product) {
	if w == nil || original == nil || w.PrivateRowJSON != "" || w.RecordHash != original.RecordHash {
		return
	}
	data, err := json.Marshal(original)
	if err != nil || len(data) > sourcePrivateFirstRowMaxBytes {
		return
	}
	if row, err := canonical.VerifyProductRecordJSON(data); err != nil || row.ProductCode != original.ProductCode || row.RecordHash != original.RecordHash {
		return
	}
	w.PrivateRowJSON = string(data)
	w.PrivateRowSHA = "sha256:" + lifecycleHash(data)
}

func (w *sourceCreationWitness) privateFirstRecord(code string) (*canonical.Product, bool) {
	if !w.valid() || w.PrivateRowJSON == "" {
		return nil, false
	}
	first, err := canonical.VerifyProductRecordJSON([]byte(w.PrivateRowJSON))
	return first, err == nil && first.ProductCode == code && first.RecordHash == w.RecordHash
}

type sourceCreationEditHold struct {
	Code          string `json:"code"`
	EventID       string `json:"event_id"`
	FirstRowHash  string `json:"first_row_hash"`
	LatestRowHash string `json:"latest_row_hash,omitempty"`
	Condition     string `json:"condition"`
}

// prepareUnanchoredCreationProjection builds a candidate for joint receiver
// verification only. It never writes to the catalog or changes either durable
// state. An anchored or attempted creation may already be on the independent
// native floor, so no projected ordinary input can omit it as if it were clear.
func prepareUnanchoredCreationProjection(journal sourceProductCreationsState, latest *canonical.Envelope) (*canonical.Envelope, []sourceCreationEditHold, error) {
	if journal.Schema != sourceProductCreationLinkSchema || !validSourceProductCreations(journal) ||
		canonical.ValidateEnvelopeIdentity(latest) != nil || latest.Source.ID != journal.SourceID || latest.Source.Dataset != journal.Dataset {
		return nil, nil, errSourceProductLifecycleScope
	}
	rows := make(map[string]string, len(latest.Products))
	for _, row := range latest.Products {
		rows[row.ProductCode] = row.RecordHash
	}
	var holds []sourceCreationEditHold
	for code, record := range journal.Seen {
		if record == nil || record.NativeWitness.catalogCommitted() || record.Delivery.State == "committed" || record.Witness.RecordHash == rows[code] {
			continue
		}
		if record.CatalogAnchor != "" || record.NativeWitness != nil || record.Delivery.State != "pending" || record.Delivery.Admissions != 0 {
			return nil, nil, errSourceProductLifecycleScope
		}
		_, retained := record.Witness.privateFirstRecord(code)
		if !retained {
			// An old journal cannot populate original bytes from the current row.
			return nil, nil, errSourceProductLifecycleScope
		}
		condition := "edited_before_anchor"
		if rows[code] == "" {
			condition = "not_in_latest_product_rows"
		}
		holds = append(holds, sourceCreationEditHold{code, record.EventID, record.Witness.RecordHash, rows[code], condition})
	}
	if len(holds) == 0 {
		return latest, nil, nil
	}
	slices.SortFunc(holds, func(a, b sourceCreationEditHold) int {
		switch {
		case a.Code < b.Code:
			return -1
		case a.Code > b.Code:
			return 1
		default:
			return 0
		}
	})
	codes := make([]string, len(holds))
	for i, hold := range holds {
		codes[i] = hold.Code
	}
	projection, err := canonical.QuarantineSnapshotProducts(latest, codes)
	if err != nil {
		return nil, nil, err
	}
	return projection, holds, nil
}
