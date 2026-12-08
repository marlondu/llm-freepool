package catalog

import (
	"strconv"
	"strings"
)

// ParamEstimate is an estimated total parameter count, in billions.
//
// The estimate is deliberately conservative: it is only used to drop models that
// are demonstrably small. When nothing in the catalog states a size, Known is
// false and the size gate leaves the decision to the operator's unknown policy.
type ParamEstimate struct {
	// Billions is the estimated total parameter count (e.g. 120 for 120B).
	Billions float64
	// Known reports whether a size was found at all.
	Known bool
	// Source names where the number came from: "hugging_face_id", "name" or
	// "description". It is recorded so an operator can see why a model was kept
	// or dropped.
	Source string
}

// EstimateParams guesses a model's total parameter count.
//
// The order matters. hugging_face_id is the only field whose size token is
// unambiguous ("nvidia/NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-BF16"), so it is
// tried first. The id and display name often carry the size for models without
// published weights ("radixark/daisyrose-27b"). The description is the last
// resort ("120B total parameters").
func EstimateParams(m Model) ParamEstimate {
	for _, field := range []struct {
		text   string
		source string
	}{
		{m.HuggingFaceID, "hugging_face_id"},
		{m.ID, "name"},
		{m.Name, "name"},
		{m.Description, "description"},
	} {
		if field.text == "" {
			continue
		}
		if v, ok := parseParamBillions(field.text); ok {
			return ParamEstimate{Billions: v, Known: true, Source: field.source}
		}
	}
	return ParamEstimate{}
}

// parseParamBillions finds the largest total-parameter token in text.
//
// It handles the shapes relays actually use:
//
//	120B          total parameters
//	1.7B          small dense models
//	8x7B          MoE spelled as a product (56B total)
//	120B-A12B     total first, active second
//
// Active-parameter tokens ("A12B", "A3B") and quantization tags ("BF16", "FP8")
// are skipped: the threshold is about total size, and 12B active out of 120B
// total is still a 120B model.
func parseParamBillions(text string) (float64, bool) {
	s := strings.ToLower(text)
	best := 0.0
	found := false
	for i := 0; i < len(s); i++ {
		if s[i] != 'b' || i == 0 || !isDigit(s[i-1]) {
			continue
		}
		// Walk back over the digits and decimal point.
		j := i - 1
		for j >= 0 && (isDigit(s[j]) || s[j] == '.') {
			j--
		}
		numStart := j + 1
		// "A12B": the character right before the digits is an active-params
		// marker, not part of a total count.
		if j >= 0 && s[j] == 'a' {
			continue
		}
		val, err := strconv.ParseFloat(s[numStart:i], 64)
		if err != nil {
			continue
		}
		// "8x7B" means eight 7B experts, i.e. 56B total.
		if j >= 0 && s[j] == 'x' {
			k := j - 1
			for k >= 0 && isDigit(s[k]) {
				k--
			}
			if k < j-1 {
				if n, err := strconv.Atoi(s[k+1 : j]); err == nil {
					val *= float64(n)
				}
			}
		}
		if !found || val > best {
			best = val
			found = true
		}
	}
	return best, found
}

func isDigit(b byte) bool { return b >= '0' && b <= '9' }
