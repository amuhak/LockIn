package question

import "testing"

func TestExplanationNamesLetters(t *testing.T) {
	for text, want := range map[string]bool{
		"A uses spare capacity. B must grow beyond capacity.":       true,
		"Option C uses breadth instead of its square root.":         true,
		"It fits in the buffer (D), so nothing is allocated.":       true,
		"B: the vector grows.":                                      true,
		"C does not allocate because 15 characters fit.":            true,
		"A push_back at full capacity allocates a larger buffer.":   false,
		"C++ guarantees elision here. Each copy adds one counter.":  false,
		"The event A and the event B are independent, so multiply.": false,
		"Let X be the number of flips. E[X] = 6.":                   false,
		"": false,
	} {
		if got := explanationNamesLetters(text); got != want {
			t.Errorf("explanationNamesLetters(%q) = %v, want %v", text, got, want)
		}
	}
}
