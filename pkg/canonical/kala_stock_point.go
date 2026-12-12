package canonical

import "encoding/json"

// NativeKalaStockPoint identifies only the physical Patris row and its
// numeric ALLANBAR/Sefaresh pair. Neither warehouse sums, transformed
// aliases, explicit null, nor a formatted string is authoritative here.
// The code is returned even if the pair is invalid, so duplicate raw rows
// remain ambiguous instead of lending one another evidence.
func NativeKalaStockPoint(row map[string]interface{}) (code string, stock, point *float64) {
	numeric := func(value interface{}) *float64 {
		switch value.(type) {
		case float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, json.Number:
			return nullableNumber(value)
		default:
			return nil
		}
	}
	return codeString(row["Code"]), numeric(row["ALLANBAR"]), numeric(row["Sefaresh"])
}
