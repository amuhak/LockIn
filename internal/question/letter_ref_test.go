package question

import "testing"

func TestThinkingAloud(t *testing.T) {
	for text, want := range map[string]bool{
		"4 is one standard deviation. Wait, recompute carefully with the stated values.": true,
		"The sum is 9. Let me recompute that.":                                           true,
		"Wait times are exponential, so the mean is 1/3.":                                false,
		"That repair would work. Checking directly: after delete_last, head is stale.":   true,
		"The lock avoids checking directly for contention.":                              false,
		"Threads wait, then wake. The consumer must wait: it has no data.":               false,
	} {
		if got := thinkingAloudRe.MatchString(text); got != want {
			t.Errorf("thinkingAloudRe(%q) = %v, want %v", text, got, want)
		}
	}
}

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
