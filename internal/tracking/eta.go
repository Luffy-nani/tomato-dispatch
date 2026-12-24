package tracking

import (
	"math"
	"time"
)

type Point struct {
	Lat float64
	Lng float64
}

type ETAInput struct {
	Status      string
	Pickup      Point
	Drop        Point
	PrepMinutes int
	AcceptedAt  *time.Time
	ReadyAt     *time.Time
	Rider       *Point
	HasRider    bool
	Now         time.Time
	SpeedKMH    float64
}

type ETA struct {
	Seconds int64
	At      time.Time
	Phase   string
	Known   bool
}

func CalculateETA(input ETAInput) ETA {
	result := ETA{Phase: "none"}
	if input.Status == "DELIVERED" || input.Status == "CANCELLED" {
		result.Known = true
		result.At = input.Now
		return result
	}
	if input.SpeedKMH <= 0 || math.IsNaN(input.SpeedKMH) || math.IsInf(input.SpeedKMH, 0) {
		return result
	}

	var seconds float64
	switch input.Status {
	case "PICKED_UP":
		if input.Rider == nil {
			return result
		}
		seconds = travelSeconds(distanceMeters(*input.Rider, input.Drop), input.SpeedKMH)
		result.Phase = "to_customer"
	default:
		prep := remainingPrepSeconds(input.PrepMinutes, input.AcceptedAt, input.ReadyAt, input.Now)
		dropoff := travelSeconds(distanceMeters(input.Pickup, input.Drop), input.SpeedKMH)
		hasRider := input.HasRider || input.Rider != nil
		if !hasRider {
			seconds = prep + dropoff
		} else {
			var pickup float64
			if input.Rider != nil {
				pickup = travelSeconds(distanceMeters(*input.Rider, input.Pickup), input.SpeedKMH)
			}
			seconds = math.Max(pickup, prep) + dropoff
			result.Phase = "to_pickup"
		}
	}
	result.Seconds = boundedSeconds(seconds)
	result.At = input.Now.Add(time.Duration(result.Seconds) * time.Second)
	result.Known = true
	return result
}

func remainingPrepSeconds(prepMinutes int, acceptedAt, readyAt *time.Time, now time.Time) float64 {
	if readyAt != nil || prepMinutes <= 0 {
		return 0
	}
	remaining := float64(prepMinutes) * 60
	if acceptedAt != nil {
		remaining -= now.Sub(*acceptedAt).Seconds()
	}
	if remaining < 0 || math.IsNaN(remaining) {
		return 0
	}
	return remaining
}

func boundedSeconds(seconds float64) int64 {
	const maxDurationSeconds = int64(math.MaxInt64 / int64(time.Second))
	if math.IsNaN(seconds) || seconds <= 0 {
		return 0
	}
	if math.IsInf(seconds, 1) || seconds >= float64(maxDurationSeconds) {
		return maxDurationSeconds
	}
	return int64(math.Ceil(seconds))
}

func distanceMeters(a, b Point) float64 {
	const earthRadiusMeters = 6371000
	lat1, lat2 := degreesToRadians(a.Lat), degreesToRadians(b.Lat)
	dLat := lat2 - lat1
	dLng := degreesToRadians(b.Lng - a.Lng)
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 2 * earthRadiusMeters * math.Asin(math.Sqrt(math.Min(1, h)))
}

func degreesToRadians(value float64) float64 {
	return value * math.Pi / 180
}

func travelSeconds(meters, speedKMH float64) float64 {
	return meters / (speedKMH * 1000 / 3600)
}
