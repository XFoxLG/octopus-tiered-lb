package thinking

import "testing"

func TestOpenAICompatEffortMapsBudgets(t *testing.T) {
	tests := []struct {
		name   string
		budget int64
		want   string
	}{
		{name: "disable", budget: BudgetNone, want: EffortNone},
		{name: "dynamic", budget: BudgetAuto, want: ""},
		{name: "minimal", budget: 512, want: EffortMinimal},
		{name: "low", budget: 1024, want: EffortLow},
		{name: "medium", budget: 8192, want: EffortMedium},
		{name: "high", budget: 24576, want: EffortHigh},
		{name: "xhigh", budget: 32768, want: EffortXHigh},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			got, err := OpenAICompatEffort("", "", &testCase.budget)
			if err != nil {
				t.Fatalf("OpenAICompatEffort() error = %v", err)
			}
			if got != testCase.want {
				t.Fatalf("OpenAICompatEffort(%d) = %q, want %q", testCase.budget, got, testCase.want)
			}
		})
	}
}

func TestOpenAICompatEffortClampsKnownGeminiLevels(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{model: "gemini-4-neon", effort: EffortMax, want: EffortXHigh},
		{model: "gemini-4-carbon", effort: EffortXHigh, want: EffortHigh},
		{model: "gemini-3.8-flash", effort: EffortMinimal, want: EffortLow},
		{model: "gemini-4-argon", effort: EffortNone, want: EffortLow},
		{model: "gpt-5.5", effort: EffortXHigh, want: EffortXHigh},
	}
	for _, testCase := range tests {
		t.Run(testCase.model+"/"+testCase.effort, func(t *testing.T) {
			got, err := OpenAICompatEffort(testCase.model, testCase.effort, nil)
			if err != nil {
				t.Fatalf("OpenAICompatEffort() error = %v", err)
			}
			if got != testCase.want {
				t.Fatalf("OpenAICompatEffort(%q, %q) = %q, want %q", testCase.model, testCase.effort, got, testCase.want)
			}
		})
	}
}

func TestOpenAICompatEffortRejectsUnknownValues(t *testing.T) {
	if _, err := OpenAICompatEffort("", "turbo", nil); err == nil {
		t.Fatal("unknown reasoning effort must fail")
	}
	invalidBudget := int64(-2)
	if _, err := OpenAICompatEffort("", "", &invalidBudget); err == nil {
		t.Fatal("budget below -1 must fail")
	}
}
