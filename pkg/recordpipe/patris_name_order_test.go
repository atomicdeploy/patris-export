package recordpipe

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestPatrisRelayNamesFromRawBytes(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "testdata", "patris-name-order.relay.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name        string `json:"case"`
		SKU         string `json:"sku"`
		Encoded     string `json:"name_hex"`
		LegacyName  string `json:"legacy_name"`
		LogicalName string `json:"logical_name"`
	}
	if err := json.Unmarshal(fixture, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) != 2 {
		t.Fatalf("want two captured field vectors, got %d", len(cases))
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			raw, err := hex.DecodeString(tc.Encoded)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range []struct {
				label       string
				rtl, bypass bool
				expected    string
			}{
				{"raw unchanged", true, true, string(raw)},
				{"legacy unchanged", false, false, tc.LegacyName},
				{"logical", true, false, tc.LogicalName},
			} {
				t.Run(m.label, func(t *testing.T) {
					result, err := Build([]map[string]interface{}{{"Code": tc.SKU, "Name": string(raw)}}, "kala.db", Options{Raw: m.bypass, RTLConversionSet: true, RTLConversion: m.rtl})
					if err != nil {
						t.Fatal(err)
					}
					if len(result.Rows) != 1 || result.Rows[0]["Name"] != m.expected || result.Rows[0]["Code"] != tc.SKU {
						t.Fatalf("SKU %s decoded rows = %#v; want Name %q and unchanged code", tc.SKU, result.Rows, m.expected)
					}
				})
			}
		})
	}
}
