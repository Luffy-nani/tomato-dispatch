package orders

import "strings"

var transitions = map[string]map[string]struct{}{
	"PLACED":    {"ACCEPTED": {}, "CANCELLED": {}},
	"ACCEPTED":  {"READY": {}, "CANCELLED": {}},
	"READY":     {"PICKED_UP": {}, "CANCELLED": {}},
	"PICKED_UP": {"DELIVERED": {}},
}

func NormalizeStatus(status string) string {
	return strings.ToUpper(strings.TrimSpace(status))
}

func IsKnownStatus(status string) bool {
	switch status {
	case "PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED":
		return true
	default:
		return false
	}
}

func CanTransition(from, to string) bool {
	_, ok := transitions[from][to]
	return ok
}
