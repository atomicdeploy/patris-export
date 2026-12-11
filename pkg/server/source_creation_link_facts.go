package server

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

// First-capture public facts supported by the WordPress product-facts allowlist.
// No catalog row, pricing input, stock balance, image claim or Woo sellability
// is copied into the journal. Future catalog edits cannot replace this record.
type sourceCreationPublicFacts struct {
	Title  string                      `json:"title,omitempty"`
	Unit   string                      `json:"unit,omitempty"`
	Weight *sourceCreationPublicWeight `json:"weight,omitempty"`
}

type sourceCreationPublicWeight struct {
	Value string `json:"value"`
	Unit  string `json:"unit"`
}

var sourceCreationFactDecimal = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})(\.[0-9]{1,9})?$`)

func captureSourceCreationPublicFacts(row *canonical.Product) string {
	facts := &sourceCreationPublicFacts{}
	if validSourceCreationFactText(row.Name, 256) {
		facts.Title = row.Name
	}
	if validSourceCreationFactText(row.Unit, 64) {
		facts.Unit = row.Unit
	}
	if row.WeightGrams != nil {
		if weight := row.WeightGrams.String(); weight != "0" && sourceCreationFactDecimal.MatchString(weight) {
			facts.Weight = &sourceCreationPublicWeight{Value: weight, Unit: "g"}
		}
	}
	raw, _ := json.Marshal(facts)
	return string(raw)
}

func validSourceCreationFactText(s string, maxRunes int) bool {
	if !utf8.ValidString(s) || strings.TrimSpace(s) == "" || utf8.RuneCountInString(s) > maxRunes || strings.ContainsAny(s, "<>") {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

func (facts *sourceCreationPublicFacts) valid() bool {
	return facts != nil && (facts.Title == "" || validSourceCreationFactText(facts.Title, 256)) &&
		(facts.Unit == "" || validSourceCreationFactText(facts.Unit, 64)) &&
		(facts.Weight == nil || (facts.Weight.Unit == "g" && facts.Weight.Value != "0" && sourceCreationFactDecimal.MatchString(facts.Weight.Value)))
}

func decodeSourceCreationPublicFacts(raw string) (*sourceCreationPublicFacts, bool) {
	var facts sourceCreationPublicFacts
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &facts) != nil || !facts.valid() {
		return nil, false
	}
	compact, _ := json.Marshal(facts)
	return &facts, string(compact) == raw
}
