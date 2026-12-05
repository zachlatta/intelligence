package scheduler

import "testing"

// A host's score is the same every time it is weighed: the terms are added in one order, so ties
// between hosts break by name, not by how floating-point rounding fell that time.
func TestScoreIsDeterministic(t *testing.T) {
	t.Parallel()
	// Terms where the order of addition changes the float sum: 15 + tiny rounds the tiny away,
	// 5 + tiny does not.
	h := &host{name: "h", allocMem: 1 << 50, allocCPUs: 8, pressure: 75}
	req := Request{Mem: (1 << 50) - 1, CPUs: 1}
	w := Weights{Fit: 0.8, Owned: 15, Pressure: 20, Sticky: 5}
	first, _ := h.score(req, "h", w)
	for range 500 {
		if got, _ := h.score(req, "h", w); got != first {
			t.Fatalf("score = %v, then %v", first, got)
		}
	}
}
