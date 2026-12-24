package support

import (
	"testing"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/tracking"
)

func TestClassifyDelayReasons(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		status string
		events []TimelineEvent
		offers int
		reason string
	}{
		{"payment", "DELIVERED", []TimelineEvent{
			{Type: "accepted", At: base.Add(20 * time.Minute)}, {Type: "ready", At: base.Add(35 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(38 * time.Minute)}, {Type: "picked_up", At: base.Add(46 * time.Minute)},
			{Type: "delivered", At: base.Add(49 * time.Minute)},
		}, 1, "PAYMENT_DELAY"},
		{"restaurant", "ACCEPTED", []TimelineEvent{
			{Type: "accepted", At: base.Add(time.Minute)}, {Type: "ready", At: base.Add(31 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(34 * time.Minute)}, {Type: "picked_up", At: base.Add(42 * time.Minute)},
			{Type: "delivered", At: base.Add(45 * time.Minute)},
		}, 0, "RESTAURANT_PREP_SLOW"},
		{"dispatch", "DELIVERED", []TimelineEvent{
			{Type: "accepted", At: base.Add(time.Minute)}, {Type: "ready", At: base.Add(16 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(25 * time.Minute)}, {Type: "picked_up", At: base.Add(33 * time.Minute)},
			{Type: "delivered", At: base.Add(36 * time.Minute)},
		}, 1, "NO_RIDER_AVAILABLE"},
		{"pickup", "DELIVERED", []TimelineEvent{
			{Type: "accepted", At: base.Add(time.Minute)}, {Type: "ready", At: base.Add(16 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(17 * time.Minute)}, {Type: "picked_up", At: base.Add(33 * time.Minute)},
			{Type: "delivered", At: base.Add(36 * time.Minute)},
		}, 1, "RIDER_PICKUP_DELAY"},
		{"delivery", "DELIVERED", []TimelineEvent{
			{Type: "accepted", At: base.Add(time.Minute)}, {Type: "ready", At: base.Add(16 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(17 * time.Minute)}, {Type: "picked_up", At: base.Add(18 * time.Minute)},
			{Type: "delivered", At: base.Add(35 * time.Minute)},
		}, 1, "RIDER_EN_ROUTE_SLOW"},
		{"reassigned", "DELIVERED", []TimelineEvent{
			{Type: "accepted", At: base.Add(time.Minute)}, {Type: "ready", At: base.Add(16 * time.Minute)},
			{Type: "offer_created", At: base.Add(17 * time.Minute)}, {Type: "offer_created", At: base.Add(18 * time.Minute)},
			{Type: "offer_accepted", At: base.Add(25 * time.Minute)}, {Type: "picked_up", At: base.Add(33 * time.Minute)},
			{Type: "delivered", At: base.Add(36 * time.Minute)},
		}, 2, "RIDER_REASSIGNED"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order := OrderFacts{
				Status: tt.status, CreatedAt: base, PrepMinutes: 15, OfferCount: tt.offers,
				Pickup: tracking.Point{Lat: 12.9, Lng: 77.5},
				Drop:   tracking.Point{Lat: 12.9, Lng: 77.5},
			}
			result := classifyDelay(order, tt.events, 20, base.Add(150*time.Minute))
			if !result.Late || result.Reason != tt.reason || result.MinutesOver <= 0 {
				t.Fatalf("classification = %+v, want late reason %s", result, tt.reason)
			}
		})
	}
}

func TestClassifyDelayNotLateForUnstartedStages(t *testing.T) {
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	order := OrderFacts{Status: "ACCEPTED", CreatedAt: base, PrepMinutes: 15}
	result := classifyDelay(order, []TimelineEvent{{Type: "accepted", At: base.Add(2 * time.Minute)}}, 20, base.Add(10*time.Minute))
	if result.Late || result.Reason != "NONE" {
		t.Fatalf("classification = %+v, want not late", result)
	}
	for _, stage := range result.Stages[2:] {
		if stage.Minutes != 0 {
			t.Errorf("unstarted %s stage minutes = %v, want 0", stage.Name, stage.Minutes)
		}
	}
}

func TestClassifyDelayCancelledOrder(t *testing.T) {
	now := time.Now().UTC()
	result := classifyDelay(OrderFacts{Status: "CANCELLED", CreatedAt: now.Add(-time.Hour)}, nil, 20, now)
	if result.Late || result.Reason != "NONE" {
		t.Fatalf("classification = %+v, want cancelled order not late", result)
	}
}
