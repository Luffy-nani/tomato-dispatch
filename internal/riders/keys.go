package riders

import "fmt"

const (
	geoKeyPattern      = "riders:geo:{%s}"
	lastSeenKeyPattern = "riders:lastseen:{%s}"
	onlineKeyPattern   = "riders:online:{%s}"
	ordersKeyPattern   = "rider:{%s}:orders"
	orderChannelPrefix = "order:"
)

type RedisKeys struct {
	Geo      string
	LastSeen string
	Online   string
}

// CityKeys keeps a city's shared Redis keys in one hash slot; a new city moves to a different slot.
// The shared tag lets multi-key scripts and transactions operate on these keys in a Redis Cluster.
func CityKeys(city string) RedisKeys {
	return RedisKeys{
		Geo:      fmt.Sprintf(geoKeyPattern, city),
		LastSeen: fmt.Sprintf(lastSeenKeyPattern, city),
		Online:   fmt.Sprintf(onlineKeyPattern, city),
	}
}

func RiderOrdersKey(riderID string) string {
	return fmt.Sprintf(ordersKeyPattern, riderID)
}

func OrderChannel(orderID string) string {
	return orderChannelPrefix + orderID
}
