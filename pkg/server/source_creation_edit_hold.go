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

type sourceCreationHoldProjection struct {
	Snapshot         *canonical.Envelope
	Holds            []sourceCreationEditHold
	RequiresCreation []string
}

func (p sourceCreationHoldProjection) ordinarySnapshot() *canonical.Envelope {
	if len(p.RequiresCreation) != 0 {
		return nil
	}
	return p.Snapshot
}

func unanchoredEditsPossible(journal sourceProductCreationsState, latest *canonical.Envelope) bool {
	if latest == nil {
		return false
	}
	rows := make(map[string]string, len(latest.Products))
	for _, row := range latest.Products {
		rows[row.ProductCode] = row.RecordHash
	}
	for code, record := range journal.Seen {
		if record != nil && record.CatalogAnchor == "" && record.Witness != nil && record.Delivery != nil && record.Delivery.State == "pending" && record.Witness.RecordHash != rows[code] {
			return true
		}
	}
	return false
}

// prepareUnanchoredCreationProjection builds a candidate for joint receiver
// verification only. It never writes to the catalog or changes either durable
// state. An anchored or attempted creation may already be on the independent
// native floor, so no projected ordinary input can omit it as if it were clear.
func prepareUnanchoredCreationProjection(journal sourceProductCreationsState, latest *canonical.Envelope) (sourceCreationHoldProjection, error) {
	if journal.Schema != sourceProductCreationLinkSchema || !validSourceProductCreations(journal) ||
		canonical.ValidateEnvelopeIdentity(latest) != nil || latest.Source.ID != journal.SourceID || latest.Source.Dataset != journal.Dataset {
		return sourceCreationHoldProjection{}, errSourceProductLifecycleScope
	}
	rows := make(map[string]string, len(latest.Products))
	for _, row := range latest.Products {
		rows[row.ProductCode] = row.RecordHash
	}
	result := sourceCreationHoldProjection{Snapshot: latest}
	for code, record := range journal.Seen {
		if record == nil || record.NativeWitness.catalogCommitted() || record.Delivery.State == "committed" {
			continue
		}
		if record.CatalogAnchor != "" || record.NativeWitness != nil || record.Delivery.State != "pending" || record.Delivery.Admissions != 0 {
			return sourceCreationHoldProjection{}, errSourceProductLifecycleScope
		}
		if record.Witness.RecordHash == rows[code] {
			// An untouched genuine creation still needs its own protected
			// native marker. A clear receiver floor alone is not permission
			// to publish it through ordinary catalog delivery.
			result.RequiresCreation = append(result.RequiresCreation, code)
			continue
		}
		_, retained := record.Witness.privateFirstRecord(code)
		if !retained {
			// An old journal cannot populate original bytes from the current row.
			return sourceCreationHoldProjection{}, errSourceProductLifecycleScope
		}
		condition := "edited_before_anchor"
		if rows[code] == "" {
			condition = "not_in_latest_product_rows"
		}
		result.Holds = append(result.Holds, sourceCreationEditHold{code, record.EventID, record.Witness.RecordHash, rows[code], condition})
	}
	slices.Sort(result.RequiresCreation)
	if len(result.Holds) == 0 {
		return result, nil
	}
	slices.SortFunc(result.Holds, func(a, b sourceCreationEditHold) int {
		switch {
		case a.Code < b.Code:
			return -1
		case a.Code > b.Code:
			return 1
		default:
			return 0
		}
	})
	codes := make([]string, len(result.Holds))
	for i, hold := range result.Holds {
		codes[i] = hold.Code
	}
	projection, err := canonical.QuarantineSnapshotProducts(latest, codes)
	if err != nil {
		return sourceCreationHoldProjection{}, err
	}
	result.Snapshot = projection
	return result, nil
}
