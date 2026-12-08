package catalog

import "testing"

func TestParseParamBillions(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		want  float64
		found bool
	}{
		{"plain", "120B", 120, true},
		{"decimal", "1.7B", 1.7, true},
		{"total and active", "NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-BF16", 120, true},
		{"active only is skipped", "mystery-A12B", 0, false},
		{"quantization tag", "model-BF16", 0, false},
		{"moe product", "mixtral-8x7B", 56, true},
		{"largest wins", "qwen4-35b-a3b", 35, true},
		{"no size", "gpt-astra-latest", 0, false},
		{"word containing b", "robotics", 0, false},
		{"suffix pt", "ERNIE-4.5-0.3B-PT", 0.3, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseParamBillions(tc.text)
			if ok != tc.found || (ok && got != tc.want) {
				t.Fatalf("parseParamBillions(%q) = (%v, %v), want (%v, %v)",
					tc.text, got, ok, tc.want, tc.found)
			}
		})
	}
}

func TestEstimateParamsPrefersHuggingFaceID(t *testing.T) {
	m := Model{
		ID:            "vendor/model-27b",
		Name:          "Vendor Model 27B",
		Description:   "A 120B model",
		HuggingFaceID: "vendor/model-120B-A12B",
	}
	est := EstimateParams(m)
	if !est.Known || est.Billions != 120 || est.Source != "hugging_face_id" {
		t.Fatalf("estimate = %+v, want 120 from hugging_face_id", est)
	}
}

func TestEstimateParamsFallsBackToNameAndDescription(t *testing.T) {
	if est := EstimateParams(Model{ID: "vendor/model-35b"}); !est.Known || est.Billions != 35 || est.Source != "name" {
		t.Fatalf("id estimate = %+v, want 35 from name", est)
	}
	if est := EstimateParams(Model{Name: "Mystery", Description: "a 550B parameter mixture"}); !est.Known || est.Billions != 550 {
		t.Fatalf("description estimate = %+v, want 550", est)
	}
	if est := EstimateParams(Model{Name: "Mystery"}); est.Known {
		t.Fatalf("unknown model reported known: %+v", est)
	}
}

func TestFilterNonChat(t *testing.T) {
	models := []Model{
		{ID: "vendor/chat", Architecture: Architecture{OutputModalities: []string{"text"}}},
		{ID: "vendor/music", Architecture: Architecture{OutputModalities: []string{"audio"}}},
		{ID: "vendor/thin"}, // no modality info: kept
	}
	got := filterNonChat(models)
	if len(got) != 2 || got[0].ID != "vendor/chat" || got[1].ID != "vendor/thin" {
		t.Fatalf("filterNonChat = %+v, want chat and thin", got)
	}
}
