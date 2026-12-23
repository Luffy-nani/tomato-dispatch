package orders

import "testing"

func TestCanTransitionTable(t *testing.T) {
	states := []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED"}
	legal := map[[2]string]bool{
		{"PLACED", "ACCEPTED"}:     true,
		{"PLACED", "CANCELLED"}:    true,
		{"ACCEPTED", "READY"}:      true,
		{"ACCEPTED", "CANCELLED"}:  true,
		{"READY", "PICKED_UP"}:     true,
		{"READY", "CANCELLED"}:     true,
		{"PICKED_UP", "DELIVERED"}: true,
	}
	for _, from := range states {
		for _, to := range states {
			t.Run(from+"_to_"+to, func(t *testing.T) {
				if got, want := CanTransition(from, to), legal[[2]string{from, to}]; got != want {
					t.Fatalf("CanTransition(%q, %q) = %t, want %t", from, to, got, want)
				}
			})
		}
	}
}

func TestNormalizeStatus(t *testing.T) {
	if got := NormalizeStatus(" ready "); got != "READY" {
		t.Fatalf("NormalizeStatus() = %q, want READY", got)
	}
}
