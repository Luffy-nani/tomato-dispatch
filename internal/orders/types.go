package orders

import "time"

type Order struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	PaymentStatus string `json:"payment_status"`
	// Total uses the same minor unit as the stored value; the payment webhook compares against this same number.
	Total        int64       `json:"total"`
	DeliveryFee  int64       `json:"delivery_fee"`
	CustomerID   string      `json:"customer_id"`
	RestaurantID string      `json:"restaurant_id"`
	RiderID      *string     `json:"rider_id"`
	Items        []OrderItem `json:"items"`
	Pickup       Location    `json:"pickup"`
	Drop         Location    `json:"drop"`
	PrepMinutes  int         `json:"prep_minutes"`
	CancelReason *string     `json:"cancel_reason"`
	CreatedAt    time.Time   `json:"created_at"`
	AcceptedAt   *time.Time  `json:"accepted_at"`
	ReadyAt      *time.Time  `json:"ready_at"`
	PickedUpAt   *time.Time  `json:"picked_up_at"`
	DeliveredAt  *time.Time  `json:"delivered_at"`
	CancelledAt  *time.Time  `json:"cancelled_at"`
	EtaSeconds   *int64      `json:"eta_seconds"`
	EtaAt        *time.Time  `json:"eta_at"`
}

type OrderItem struct {
	Name  string `json:"name"`
	Qty   int    `json:"qty"`
	Price int64  `json:"price"`
}

type Location struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type Actor struct {
	Role      string
	UserID    string
	ProfileID string
}
