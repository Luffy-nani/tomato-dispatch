package dispatch

import "testing"

func TestSurgeLevelThresholdAndCap(t *testing.T) {
	tests := []struct {
		name      string
		demand    int
		supply    int
		threshold float64
		max       float64
		want      float64
	}{
		{"under threshold", 3, 2, 1.5, 2, 1},
		{"above threshold", 5, 2, 1.5, 2, 2},
		{"capped", 30, 3, 1.5, 2, 2},
		{"zero supply", 2, 0, 1.5, 2, 1.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := surgeLevel(tt.demand, tt.supply, tt.threshold, tt.max); got != tt.want {
				t.Fatalf("surgeLevel() = %v, want %v", got, tt.want)
			}
		})
	}
}
