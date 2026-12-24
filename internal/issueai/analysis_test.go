package issueai

import (
	"slices"
	"strings"
	"testing"
)

func TestParseIssueAIAnalysisToleranceAndValidation(t *testing.T) {
	valid := `{"summary":"checkout fails","probable_causes":[{"cause":"database timeout","confidence":"high","evidence":"trace error span"}],"suggested_actions":["inspect database latency"]}`
	for _, input := range []string{valid, "```json\n" + valid + "\n```", "result: " + valid + " trailing"} {
		got, err := ParseAnalysis(input)
		if err != nil || got.Summary != "checkout fails" || got.ProbableCauses[0].Confidence != "high" {
			t.Fatalf("input=%q got=%#v err=%v", input, got, err)
		}
	}
	tooLong := strings.Repeat("界", 151)
	invalid := []string{
		`{"summary":"","probable_causes":[],"suggested_actions":[]}`,
		`{"summary":"x","probable_causes":[{"cause":"x","confidence":"certain","evidence":"y"}],"suggested_actions":["z"]}`,
		`{"summary":"x","probable_causes":[{"cause":"x","confidence":"low","evidence":"y"}],"suggested_actions":["z"],"extra":true}`,
		`{"summary":"` + tooLong + `","probable_causes":[{"cause":"x","confidence":"low","evidence":"y"}],"suggested_actions":["z"]}`,
		`{"summary":"x","probable_causes":[{"cause":"` + strings.Repeat(
			"c",
			301,
		) + `","confidence":"low","evidence":"y"}],"suggested_actions":["z"]}`,
		`{"summary":"x","probable_causes":[{"cause":"x","confidence":"low","evidence":"y"}],"suggested_actions":["` + strings.Repeat(
			"a",
			501,
		) + `"]}`,
	}
	for _, input := range invalid {
		if _, err := ParseAnalysis(input); err == nil {
			t.Fatalf("expected invalid contract: %s", input)
		}
	}
}

func TestValidateAnalysisBoundaries(t *testing.T) {
	cause := Cause{Cause: strings.Repeat("界", 300), Evidence: strings.Repeat("证", 500), Confidence: " medium "}
	valid := Analysis{
		Summary:          " " + strings.Repeat("摘", 150) + " ",
		ProbableCauses:   slices.Repeat([]Cause{cause}, 5),
		SuggestedActions: slices.Repeat([]string{strings.Repeat("行", 500)}, 8),
	}
	if got, err := ValidateAnalysis(
		valid,
	); err != nil || got.ProbableCauses[0].Confidence != "medium" ||
		got.Summary != strings.TrimSpace(valid.Summary) {
		t.Fatal(got, err)
	}
	for _, change := range []func(*Analysis){
		func(a *Analysis) { a.Summary = " " },
		func(a *Analysis) { a.ProbableCauses = nil },
		func(a *Analysis) { a.ProbableCauses = append(a.ProbableCauses, cause) },
		func(a *Analysis) { a.ProbableCauses[4].Cause = " " },
		func(a *Analysis) { a.ProbableCauses[4].Evidence = " " },
		func(a *Analysis) { a.ProbableCauses[4].Evidence += "x" },
		func(a *Analysis) { a.SuggestedActions = nil },
		func(a *Analysis) { a.SuggestedActions = append(a.SuggestedActions, "x") },
		func(a *Analysis) { a.SuggestedActions[7] = " " },
	} {
		a := valid
		a.ProbableCauses = slices.Clone(valid.ProbableCauses)
		a.SuggestedActions = slices.Clone(valid.SuggestedActions)
		change(&a)
		if _, err := ValidateAnalysis(a); err == nil {
			t.Errorf("accepted invalid analysis %+v", a)
		}
	}
}
