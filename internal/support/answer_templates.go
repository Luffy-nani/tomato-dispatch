package support

import (
	"fmt"
	"math"
)

func templateAnswer(intent string, order OrderFacts, eta ETAFacts, delay DelayClassification) string {
	status := order.Status
	if status == "" {
		return "I can help with order location and delivery delays, but I couldn't find an order to check."
	}
	if status == "CANCELLED" {
		return fmt.Sprintf("Your order status is %s (cancelled). This order was cancelled. %s", status, etaText(eta, status))
	}
	statusLine := fmt.Sprintf("Your order status is %s (%s).", status, statusText(status))
	if intent == "other" {
		return "I can help with order location and delivery delays. " + statusLine + " " + etaText(eta, status)
	}
	if intent == "why_late" {
		if !delay.Late {
			return statusLine + " There is no classified delay at this time. " + etaText(eta, status)
		}
		return fmt.Sprintf("%s The delay reason is %s, about %d %s over the expected time.",
			statusLine, reasonText(delay.Reason), delay.MinutesOver, minuteWord(delay.MinutesOver)) + " " + etaText(eta, status)
	}
	return statusLine + " " + etaText(eta, status)
}

func etaText(eta ETAFacts, status string) string {
	if eta.Known && status == "DELIVERED" {
		return "The order has been delivered."
	}
	if eta.Known && status == "CANCELLED" {
		return "The order was cancelled, so no delivery ETA applies."
	}
	if eta.Known {
		if eta.ETASeconds <= 0 {
			return "The estimated time is now."
		}
		minutes := int(math.Ceil(float64(eta.ETASeconds) / 60))
		return fmt.Sprintf("The estimated time is about %d %s.", minutes, minuteWord(minutes))
	}
	return "The estimated time is not available yet."
}

func minuteWord(minutes int) string {
	if minutes == 1 {
		return "minute"
	}
	return "minutes"
}

func statusText(status string) string {
	switch status {
	case "PLACED":
		return "placed"
	case "ACCEPTED":
		return "accepted"
	case "READY":
		return "ready"
	case "PICKED_UP":
		return "picked up"
	case "DELIVERED":
		return "delivered"
	case "CANCELLED":
		return "cancelled"
	default:
		return "currently being processed"
	}
}

func reasonText(reason string) string {
	switch reason {
	case "PAYMENT_DELAY":
		return "payment processing"
	case "RESTAURANT_PREP_SLOW":
		return "restaurant preparation"
	case "NO_RIDER_AVAILABLE":
		return "no rider being available"
	case "RIDER_PICKUP_DELAY":
		return "rider pickup"
	case "RIDER_EN_ROUTE_SLOW":
		return "rider travel"
	case "RIDER_REASSIGNED":
		return "rider reassignment"
	default:
		return "no delay"
	}
}
