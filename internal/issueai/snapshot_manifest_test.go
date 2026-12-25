package issueai

import "testing"

func TestContextOmissionManifestValidation(t *testing.T) {
	valid := func() ContextOmissionManifest {
		return ContextOmissionManifest{
			Version:         1,
			DigestAlgorithm: "sha256",
			BudgetBytes:     100,
			TotalBytes:      50,
			IncludedBytes:   40,
			OverheadBytes:   10,
			Categories: []ContextCategoryManifest{{
				Category: ContextCategoryTraceAndLogs, Reason: ContextOmissionReasonSourceUnavailable,
				UnavailableSources: []ContextSourceName{ContextSourceTraceLogs},
				CandidateItems:     3, IncludedItems: 2, OmittedItems: 1, TruncatedItems: 1,
				CandidateBytes: 60, IncludedBytes: 40, OmittedBytes: 20,
			}},
		}
	}
	if err := ValidateContextOmissionManifest(valid()); err != nil {
		t.Fatal(err)
	}
	for name, corrupt := range map[string]func(*ContextOmissionManifest){
		"empty": func(m *ContextOmissionManifest) {
			m.Categories = nil
			m.IncludedBytes, m.OverheadBytes = 0, m.TotalBytes
		},
		"duplicate category": func(m *ContextOmissionManifest) {
			m.Categories = append(m.Categories, ContextCategoryManifest{Category: m.Categories[0].Category, Reason: ContextOmissionReasonNone})
		},
		"duplicate source": func(m *ContextOmissionManifest) {
			m.Categories[0].UnavailableSources = []ContextSourceName{ContextSourceTrace, ContextSourceTrace}
		},
		"sum":         func(m *ContextOmissionManifest) { m.IncludedBytes++; m.OverheadBytes-- },
		"total":       func(m *ContextOmissionManifest) { m.TotalBytes++ },
		"over budget": func(m *ContextOmissionManifest) { m.BudgetBytes = m.TotalBytes - 1 },
		"version":     func(m *ContextOmissionManifest) { m.Version++ },
		"digest":      func(m *ContextOmissionManifest) { m.DigestAlgorithm = "unknown" },
		"category":    func(m *ContextOmissionManifest) { m.Categories[0].Category = "unknown" },
		"reason":      func(m *ContextOmissionManifest) { m.Categories[0].Reason = "unknown" },
		"source": func(m *ContextOmissionManifest) {
			m.Categories[0].UnavailableSources = []ContextSourceName{ContextSourceTrace, "unknown"}
		},
		"cleaning": func(m *ContextOmissionManifest) { m.Cleaning.LongFieldsClipped = -1 },
		"budget":   func(m *ContextOmissionManifest) { m.BudgetBytes = -1 },
		"limit":    func(m *ContextOmissionManifest) { m.Categories[0].CandidateLimit = -1 },
		"negative items": func(m *ContextOmissionManifest) {
			m.Categories[0].OmittedItems = -1
			m.Categories[0].CandidateItems = 1
		},
		"negative bytes": func(m *ContextOmissionManifest) {
			m.Categories[0].IncludedBytes = -1
			m.Categories[0].CandidateBytes = 19
		},
		"items":     func(m *ContextOmissionManifest) { m.Categories[0].CandidateItems++ },
		"bytes":     func(m *ContextOmissionManifest) { m.Categories[0].CandidateBytes++ },
		"truncated": func(m *ContextOmissionManifest) { m.Categories[0].TruncatedItems = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			m := valid()
			corrupt(&m)
			if ValidateContextOmissionManifest(m) == nil {
				t.Fatal("accepted invalid manifest")
			}
		})
	}
}
