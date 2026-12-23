package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/payments"
	"github.com/google/uuid"
)

func main() {
	endpoint := flag.String("url", "http://localhost:8080/api/payments/webhook", "payment webhook URL")
	secret := flag.String("secret", os.Getenv("WEBHOOK_SECRET"), "webhook signing secret")
	orderID := flag.String("order", "", "order UUID")
	amount := flag.Int64("amount", 50000, "payment amount in paise")
	eventID := flag.String("id", "evt_"+uuid.NewString(), "provider event ID")
	eventType := flag.String("type", "payment.succeeded", "provider event type")
	age := flag.Int64("age", 0, "seconds to subtract from the signature timestamp")
	tamper := flag.Bool("tamper", false, "change the body after signing")
	flag.Parse()

	if *secret == "" {
		fmt.Fprintln(os.Stderr, "-secret or WEBHOOK_SECRET is required")
		os.Exit(2)
	}
	if *orderID == "" {
		fmt.Fprintln(os.Stderr, "-order is required")
		os.Exit(2)
	}
	body, err := json.Marshal(struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			OrderID string `json:"order_id"`
			Amount  int64  `json:"amount"`
		} `json:"data"`
	}{ID: *eventID, Type: *eventType, Data: struct {
		OrderID string `json:"order_id"`
		Amount  int64  `json:"amount"`
	}{OrderID: *orderID, Amount: *amount}})
	if err != nil {
		fmt.Fprintln(os.Stderr, "encode webhook body:", err)
		os.Exit(1)
	}

	timestamp := time.Now().Unix() - *age
	signature := payments.Sign(*secret, timestamp, body)
	if *tamper {
		body = append(body, ' ')
	}
	request, err := http.NewRequest(http.MethodPost, *endpoint, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "create webhook request:", err)
		os.Exit(1)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Signature", signature)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		fmt.Fprintln(os.Stderr, "send webhook request:", err)
		os.Exit(1)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read webhook response:", err)
		os.Exit(1)
	}
	fmt.Printf("HTTP %s\n%s\n", response.Status, responseBody)
}
