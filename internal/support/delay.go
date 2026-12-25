package support

import (
	"math"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
)

const (
	ExpectedPaymentMinutes  = 5
	ExpectedDispatchMinutes = 3
	ExpectedPickupMinutes   = 8
	DeliveryBufferMinutes   = 3
	DeliveryMultiplier      = 1.5
)

type DelayStage struct {
	Name            string  `json:"name"`
	Minutes         float64 `json:"minutes"`
	ExpectedMinutes float64 `json:"expected_minutes"`
}

type DelayClassification struct {
	Late        bool         `json:"late"`
	Reason      string       `json:"reason"`
	MinutesOver int          `json:"minutes_over"`
	Stages      []DelayStage `json:"stages"`
}

func classifyDelay(order OrderFacts, timeline []TimelineEvent, speedKMH float64, now time.Time) DelayClassification {
	result := DelayClassification{Reason: "NONE", Stages: make([]DelayStage, 0, 5)}
	if order.Status == "CANCELLED" {
		return result
	}
	events := make(map[string]time.Time, len(timeline))
	offerCount := 0
	for _, event := range timeline {
		if _, exists := events[event.Type]; !exists {
			events[event.Type] = event.At
		}
		if event.Type == "offer_created" {
			offerCount++
		}
	}
	if order.OfferCount > offerCount {
		offerCount = order.OfferCount
	}
	expectedDelivery := float64(DeliveryBufferMinutes)
	if speedKMH > 0 {
		expectedDelivery += distanceKM(order.Pickup, order.Drop) / speedKMH * 60 * DeliveryMultiplier
	}
	expected := []float64{
		ExpectedPaymentMinutes, float64(order.PrepMinutes), ExpectedDispatchMinutes,
		ExpectedPickupMinutes, expectedDelivery,
	}
	names := []string{"payment", "restaurant", "dispatch", "pickup", "delivery"}
	starts := []time.Time{order.CreatedAt, eventTime(events, "accepted"), eventTime(events, "ready"),
		eventTime(events, "offer_accepted"), eventTime(events, "picked_up")}
	ends := []time.Time{eventTime(events, "accepted"), eventTime(events, "ready"),
		eventTime(events, "offer_accepted"), eventTime(events, "picked_up"), eventTime(events, "delivered")}
	if starts[4].IsZero() && order.Status == "PICKED_UP" {
		starts[4] = eventTime(events, "picked_up")
	}
	var expectedTotal float64
	largestExcess := 0.0
	largestStage := -1
	for i := range names {
		expectedTotal += expected[i]
		if starts[i].IsZero() {
			result.Stages = append(result.Stages, DelayStage{Name: names[i], ExpectedMinutes: expected[i]})
			continue
		}
		end := ends[i]
		if end.IsZero() {
			end = now
		}
		minutes := math.Max(0, end.Sub(starts[i]).Minutes())
		result.Stages = append(result.Stages, DelayStage{
			Name: names[i], Minutes: math.Round(minutes*10) / 10, ExpectedMinutes: math.Round(expected[i]*10) / 10,
		})
		if minutes > expected[i] && minutes-expected[i] > largestExcess {
			largestExcess = minutes - expected[i]
			largestStage = i
		}
	}
	totalElapsed := now.Sub(order.CreatedAt).Minutes()
	if delivered, ok := events["delivered"]; ok {
		totalElapsed = delivered.Sub(order.CreatedAt).Minutes()
	}
	if largestStage < 0 || totalElapsed <= expectedTotal {
		return result
	}
	result.Late = true
	result.MinutesOver = int(math.Ceil(largestExcess))
	switch largestStage {
	case 0:
		result.Reason = "PAYMENT_DELAY"
	case 1:
		result.Reason = "RESTAURANT_PREP_SLOW"
	case 2:
		result.Reason = "NO_RIDER_AVAILABLE"
		if offerCount > 1 {
			result.Reason = "RIDER_REASSIGNED"
		}
	case 3:
		result.Reason = "RIDER_PICKUP_DELAY"
	case 4:
		result.Reason = "RIDER_EN_ROUTE_SLOW"
	}
	return result
}

func eventTime(events map[string]time.Time, name string) time.Time {
	return events[name]
}

func distanceKM(a, b tracking.Point) float64 {
	const earthRadiusKM = 6371
	lat1, lat2 := a.Lat*math.Pi/180, b.Lat*math.Pi/180
	dLat, dLng := lat2-lat1, (b.Lng-a.Lng)*math.Pi/180
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earthRadiusKM * math.Asin(math.Sqrt(math.Min(1, h)))
}
