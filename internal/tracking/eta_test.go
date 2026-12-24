package tracking

import (
	"testing"
	"time"
)

func TestCalculateETA(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	t.Run("known coordinates", func(t *testing.T) {
		result := CalculateETA(ETAInput{
			Status: "PICKED_UP", Rider: &Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			Now: now, SpeedKMH: 60,
		})
		if !result.Known || result.Seconds != 6672 || result.Phase != "to_customer" {
			t.Fatalf("ETA = %+v, want 6672 seconds to_customer", result)
		}
	})

	t.Run("prep time dominates nearby rider", func(t *testing.T) {
		acceptedAt := now
		result := CalculateETA(ETAInput{
			Status: "ACCEPTED", Pickup: Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			PrepMinutes: 30, AcceptedAt: &acceptedAt, Rider: &Point{Lat: 0, Lng: 0},
			Now: now, SpeedKMH: 60,
		})
		if result.Seconds != 8472 || result.Phase != "to_pickup" {
			t.Fatalf("ETA = %+v, want 8472 seconds to_pickup", result)
		}
	})

	t.Run("picked up uses rider to drop", func(t *testing.T) {
		result := CalculateETA(ETAInput{
			Status: "PICKED_UP", Rider: &Point{Lat: 0, Lng: 0}, Pickup: Point{Lat: 50, Lng: 50},
			Drop: Point{Lat: 0, Lng: 1}, Now: now, SpeedKMH: 60,
		})
		if result.Seconds != 6672 || result.Phase != "to_customer" {
			t.Fatalf("ETA = %+v, want direct rider-to-drop ETA", result)
		}
	})

	t.Run("terminal states have zero eta", func(t *testing.T) {
		for _, status := range []string{"DELIVERED", "CANCELLED"} {
			result := CalculateETA(ETAInput{Status: status, Now: now, SpeedKMH: 20})
			if !result.Known || result.Seconds != 0 || result.Phase != "none" {
				t.Errorf("%s ETA = %+v, want known zero with phase none", status, result)
			}
		}
	})

	t.Run("no rider gives rough estimate", func(t *testing.T) {
		result := CalculateETA(ETAInput{
			Status: "READY", Pickup: Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			PrepMinutes: 15, Now: now, SpeedKMH: 60,
		})
		if !result.Known || result.Phase != "none" || result.Seconds != 7572 {
			t.Fatalf("ETA = %+v, want rough estimate with phase none", result)
		}
	})

	t.Run("assigned rider without a position uses pickup phase", func(t *testing.T) {
		result := CalculateETA(ETAInput{
			Status: "ACCEPTED", Pickup: Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			PrepMinutes: 5, HasRider: true, Now: now, SpeedKMH: 60,
		})
		if !result.Known || result.Phase != "to_pickup" || result.Seconds != 6972 {
			t.Fatalf("ETA = %+v, want 6972 seconds to_pickup", result)
		}
	})

	t.Run("very low speed stays a nonnegative representable integer", func(t *testing.T) {
		result := CalculateETA(ETAInput{
			Status: "PICKED_UP", Rider: &Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			Now: now, SpeedKMH: 1e-300,
		})
		if !result.Known || result.Seconds < 0 {
			t.Fatalf("ETA = %+v, want a known nonnegative estimate", result)
		}
	})

	t.Run("elapsed prep is floored at zero", func(t *testing.T) {
		acceptedAt := now.Add(-time.Hour)
		result := CalculateETA(ETAInput{
			Status: "ACCEPTED", Pickup: Point{Lat: 0, Lng: 0}, Drop: Point{Lat: 0, Lng: 1},
			PrepMinutes: 10, AcceptedAt: &acceptedAt, Now: now, SpeedKMH: 60,
		})
		if result.Seconds != 6672 {
			t.Fatalf("ETA = %+v, want dropoff travel only", result)
		}
	})
}
