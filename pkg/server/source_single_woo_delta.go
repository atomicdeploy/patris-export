package server

import (
	"errors"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"reflect"
)

var errSingleWooDeltaPeerUnavailable = errors.New("single-Woo delta receiver capability not enrolled")

// singleWooCostStockDelta compares the exact acknowledged source snapshot
// with current local facts. The local snapshot is never a transport fallback.
func singleWooCostStockDelta(cfg updateout.Config, event updateout.Event, prior *canonical.Envelope, allowRevert ...map[string]immediateIntent) bool {
	cfg = updateout.Normalize(cfg)
	delta, target := event.Contract, event.SnapshotContract
	if cfg.Mode != "changes" || event.Type != "update" || delta == nil || target == nil ||
		delta.EventType != "update" || len(delta.Products) == 0 || len(delta.Products) > creationLinkItemMax || len(delta.DeletedCodes) != 0 ||
		canonical.ValidateEnvelopeIdentity(prior) != nil || canonical.ValidateEnvelopeIdentity(target) != nil ||
		!target.Source.SameIdentity(delta.Source) || prior.Source.ID != target.Source.ID || prior.Source.Dataset != target.Source.Dataset ||
		prior.InputMode != target.InputMode || prior.FormulaID != target.FormulaID || prior.LocalCurrency != target.LocalCurrency ||
		len(prior.Products) != len(target.Products) || !reflect.DeepEqual(prior.Categories, target.Categories) ||
		!reflect.DeepEqual(prior.ExcludedCodes, target.ExcludedCodes) || !reflect.DeepEqual(prior.QuarantinedCodes, target.QuarantinedCodes) {
		return false
	}
	changed := make(map[string]canonical.Product)
	unchanged := make(map[string]canonical.Product)
	for i, b := range target.Products {
		a := prior.Products[i]
		if a.ProductCode != b.ProductCode {
			return false
		}
		x, y := a, b
		x.RecordHash, y.RecordHash = "", ""
		x.SourceUpdatedAt = y.SourceUpdatedAt
		if reflect.DeepEqual(x, y) {
			unchanged[b.ProductCode] = b
			continue
		}
		// Only actual absolute stock or purchase-cost facts may account for a record change.
		x.TotalStock, x.WarehouseStock, x.ForeignPrice, x.PurchasePriceSource = y.TotalStock, y.WarehouseStock, y.ForeignPrice, y.PurchasePriceSource
		if !reflect.DeepEqual(x, y) {
			return false
		}
		changed[b.ProductCode] = b
	}
	for _, row := range delta.Products {
		want, ok := changed[row.ProductCode]
		if !ok && len(allowRevert) == 1 {
			intent, retained := allowRevert[0][row.ProductCode]
			if retained && (intent.Stock != nil || intent.PurchaseCost != nil) {
				want, ok = unchanged[row.ProductCode]
			}
		}
		if !ok || !reflect.DeepEqual(want, row) {
			return false
		}
		delete(changed, row.ProductCode)
	}
	return len(changed) == 0
}
