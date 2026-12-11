package server

import (
	"encoding/json"
	"strings"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

// Keep this projection separate from WordPress's public witness facts. An
// older capture with no staff facts retains its original wire bytes forever.
type sourceCreationStreamProduct struct {
	sourceCreationPublicFacts
	CategoryCode string `json:"category_code,omitempty"`
	CategoryName string `json:"category_name,omitempty"`
	Serial       string `json:"serial,omitempty"`
}

type sourceCreationStaffFacts struct {
	CategoryCode       string `json:"category_code,omitempty"`
	CategoryName       string `json:"category_name,omitempty"`
	CategoryRecordHash string `json:"category_record_hash,omitempty"`
	Serial             string `json:"serial,omitempty"`
}

func indexFirstCaptureCategories(categories []canonical.Category) map[string]*canonical.Category {
	byCode := make(map[string]*canonical.Category, len(categories))
	for i := range categories {
		category := &categories[i]
		if _, duplicate := byCode[category.CategoryCode]; duplicate {
			byCode[category.CategoryCode] = nil
		} else {
			byCode[category.CategoryCode] = category
		}
	}
	return byCode
}

func validRecordedCreationSerial(serial, code string) bool {
	if !validSourceCreationFactText(serial, 128) {
		return false
	}
	value := strings.TrimSpace(serial)
	if code != "" && strings.EqualFold(value, code) {
		return false
	}
	switch strings.ToLower(value) {
	case "-", "--", "–", "—", "n/a", "na", "none", "null", "unknown", "نامشخص", "ندارد", "بدون سریال":
		return false
	}
	return strings.Trim(value, "0۰٠") != ""
}

// Called only while persisting a newly discovered first record. In particular,
// never reconstruct a name from a later category map, even after restart.
func (w *sourceCreationWitness) sealStreamStaffFacts(row *canonical.Product, category *canonical.Category) {
	facts := sourceCreationStaffFacts{}
	if validSourceCreationFactText(row.CategoryCode, 128) {
		facts.CategoryCode = row.CategoryCode
		if category != nil && category.CategoryCode == row.CategoryCode &&
			validSourceCreationFactText(category.Name, 256) && canonical.VerifyCategoryRecord(*category) == nil {
			facts.CategoryName, facts.CategoryRecordHash = category.Name, category.RecordHash
		}
	}
	if validRecordedCreationSerial(row.Serial, row.ProductCode) {
		facts.Serial = row.Serial
	}
	if facts != (sourceCreationStaffFacts{}) {
		raw, _ := json.Marshal(facts)
		w.StaffFactsJSON = string(raw)
		w.StaffFactsSHA = "sha256:" + lifecycleHash(raw)
	}
}

func (w *sourceCreationWitness) streamStaffFacts() (sourceCreationStaffFacts, bool) {
	var facts sourceCreationStaffFacts
	if w.StaffFactsJSON == "" {
		return facts, w.StaffFactsSHA == ""
	}
	if w.PrivateRowJSON == "" || len(w.StaffFactsJSON) > 4096 ||
		w.StaffFactsSHA != "sha256:"+lifecycleHash([]byte(w.StaffFactsJSON)) ||
		json.Unmarshal([]byte(w.StaffFactsJSON), &facts) != nil ||
		(facts.CategoryCode == "" && facts.Serial == "") ||
		(facts.CategoryCode != "" && !validSourceCreationFactText(facts.CategoryCode, 128)) ||
		(facts.Serial != "" && !validRecordedCreationSerial(facts.Serial, "")) ||
		(facts.CategoryName == "" && facts.CategoryRecordHash != "") ||
		(facts.CategoryName != "" && (facts.CategoryCode == "" || !validSourceCreationFactText(facts.CategoryName, 256) ||
			!validDiscoveryDigest(facts.CategoryRecordHash))) {
		return facts, false
	}
	raw, _ := json.Marshal(facts)
	return facts, string(raw) == w.StaffFactsJSON
}
