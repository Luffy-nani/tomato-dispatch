package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Luffy-nani/tomato-dispatch/internal/payments"
)

type point struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

type config struct {
	url      string
	riders   int
	orders   int
	duration time.Duration
	capacity int
	secret   string
	origin   point
	radiusKM float64
	seed     int64
}

type actor struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity,omitempty"`
}

type actorsResponse struct {
	Riders      []actor `json:"riders"`
	Restaurants []actor `json:"restaurants"`
	Customers   []actor `json:"customers"`
}

type orderResponse struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"`
	Total       int64      `json:"total"`
	Pickup      point      `json:"pickup"`
	Drop        point      `json:"drop"`
	CreatedAt   time.Time  `json:"created_at"`
	ReadyAt     *time.Time `json:"ready_at"`
	DeliveredAt *time.Time `json:"delivered_at"`
}

type offer struct {
	ID      string `json:"offer_id"`
	OrderID string `json:"order_id"`
}

type offersResponse struct {
	Offers []offer `json:"offers"`
}

type riderResponse struct {
	Load     int `json:"load"`
	Capacity int `json:"capacity"`
}

type statusEvent struct {
	Status string `json:"status"`
}

type orderState struct {
	response    orderResponse
	customer    actor
	restaurant  actor
	readyAt     time.Time
	createdAt   time.Time
	deliveredAt time.Time
	offerSeen   bool
}

type riderState struct {
	actor
	mu        sync.Mutex
	position  point
	active    int
	reserved  int
	tasks     map[string]*riderTask
	decisions map[string]offerDecision
}

type riderTask struct {
	orderID string
	pickup  point
	drop    point
	stage   string
}

type offerDecision struct {
	action string
	at     time.Time
}

type trackedOrder struct {
	mu             sync.Mutex
	statusEvents   int
	locationEvents int
	etaEvents      int
	endedDelivered bool
	closed         bool
}

type simulator struct {
	cfg     config
	client  *http.Client
	random  *lockedRandom
	ctx     context.Context
	cancel  context.CancelFunc
	started time.Time

	mu                       sync.Mutex
	orders                   map[string]*orderState
	acceptedBy               map[string]string
	acceptViolationDetails   []string
	latencies                []float64
	deliveryTimes            []float64
	duplicateCreateExpected  int
	duplicateCreatePassed    int
	duplicateWebhookExpected int
	duplicateWebhookPassed   int
	lateAcceptExpected       int
	lateAcceptPassed         int
	ignoredExpected          int
	ignoredExpired           int
	loadViolation            bool
	loadViolationDetails     []string
	workflowErrors           []string
	tracked                  map[string]*trackedOrder
	deliveryWG               sync.WaitGroup

	riders      []*riderState
	restaurants []actor
	customers   []actor
	trackIDs    map[int]bool

	created        atomic.Int64
	delivered      atomic.Int64
	pings          atomic.Int64
	offersExpired  atomic.Int64
	acceptAttempts atomic.Int64
	acceptSuccess  atomic.Int64
	ridersUsed     sync.Map
	responses5xx   atomic.Int64
	responses429   atomic.Int64
}

type lockedRandom struct {
	mu sync.Mutex
	r  *rand.Rand
}

func (r *lockedRandom) intn(n int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Intn(n)
}

func (r *lockedRandom) float64() float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.r.Float64()
}

func (r *lockedRandom) duration(min, max time.Duration) time.Duration {
	return min + time.Duration(r.float64()*float64(max-min))
}

func main() {
	cfg := parseFlags()
	if err := validateConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.duration+3*time.Minute)
	defer cancel()

	sim := &simulator{
		cfg: cfg,
		client: &http.Client{Transport: &http.Transport{
			MaxIdleConns: 512, MaxIdleConnsPerHost: 512, MaxConnsPerHost: 512,
			IdleConnTimeout: 90 * time.Second,
		}},
		random: &lockedRandom{r: rand.New(rand.NewSource(cfg.seed))},
		ctx:    ctx, cancel: cancel, started: time.Now(),
		orders: make(map[string]*orderState), acceptedBy: make(map[string]string),
		tracked: make(map[string]*trackedOrder), trackIDs: make(map[int]bool),
	}
	if err := sim.run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	report, passed := sim.report()
	fmt.Print(report)
	if err := os.WriteFile("simulate-report.md", []byte(report), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write simulate-report.md: %v\n", err)
		passed = false
	}
	if !passed {
		os.Exit(1)
	}
}

func parseFlags() config {
	var cfg config
	flag.StringVar(&cfg.url, "url", "http://localhost:8080", "server base URL")
	flag.IntVar(&cfg.riders, "riders", 100, "number of rider actors")
	flag.IntVar(&cfg.orders, "orders", 300, "number of orders to create")
	flag.DurationVar(&cfg.duration, "duration", 2*time.Minute, "time over which orders are released")
	flag.IntVar(&cfg.capacity, "capacity", 2, "capacity per rider")
	flag.StringVar(&cfg.secret, "secret", "whsec_aiopen_r2_test", "payment webhook signing secret")
	flag.Float64Var(&cfg.origin.Lat, "lat", 17.385, "simulation center latitude")
	flag.Float64Var(&cfg.origin.Lng, "lng", 78.4867, "simulation center longitude")
	flag.Float64Var(&cfg.radiusKM, "radius-km", 3, "delivery radius in kilometers")
	flag.Int64Var(&cfg.seed, "seed", 1, "random seed")
	flag.Parse()
	return cfg
}

func validateConfig(cfg config) error {
	if strings.TrimSpace(cfg.url) == "" || cfg.riders < 1 || cfg.riders > 500 || cfg.orders < 1 ||
		cfg.duration <= 0 || cfg.capacity < 1 || cfg.capacity > 10 || cfg.secret == "" ||
		cfg.origin.Lat < -90 || cfg.origin.Lat > 90 || cfg.origin.Lng < -180 || cfg.origin.Lng > 180 ||
		cfg.radiusKM <= 0 {
		return errors.New("invalid simulator configuration")
	}
	return nil
}

func (s *simulator) run() error {
	actors, err := s.createActors()
	if err != nil {
		s.addError("create actors: " + err.Error())
		return err
	}
	s.riders = make([]*riderState, 0, len(actors.Riders))
	for _, rider := range actors.Riders {
		s.riders = append(s.riders, &riderState{
			actor: rider, position: s.randomPoint(s.cfg.origin, s.cfg.radiusKM),
			tasks: make(map[string]*riderTask), decisions: make(map[string]offerDecision),
		})
	}
	s.restaurants, s.customers = actors.Restaurants, actors.Customers
	if len(s.riders) == 0 || len(s.restaurants) == 0 || len(s.customers) == 0 {
		err := errors.New("actor endpoint returned no riders, restaurants, or customers")
		s.addError(err.Error())
		return err
	}

	var riderWG sync.WaitGroup
	for _, rider := range s.riders {
		riderWG.Add(1)
		go func(rider *riderState) {
			defer riderWG.Done()
			s.runRider(rider)
		}(rider)
	}
	s.chooseTrackedOrders()
	s.scheduleOrders()
	s.awaitDelivery()
	s.awaitOfferExpiries()
	s.awaitTracking()
	s.cancel()
	riderWG.Wait()
	s.deliveryWG.Wait()
	return nil
}

func (s *simulator) createActors() (actorsResponse, error) {
	body, _ := json.Marshal(map[string]any{
		"riders": s.cfg.riders, "restaurants": 10, "customers": 50,
		"near": s.cfg.origin, "rider_capacity": s.cfg.capacity,
	})
	var response actorsResponse
	status, err := s.request(s.ctx, http.MethodPost, "/api/eval/actors", "", body, nil, &response)
	if err != nil {
		return actorsResponse{}, err
	}
	if status != http.StatusOK {
		return actorsResponse{}, fmt.Errorf("create actors returned HTTP %d: %s", status, string(body))
	}
	return response, nil
}

func (s *simulator) scheduleOrders() {
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < s.cfg.orders; i++ {
		releaseAt := start.Add(time.Duration(i) * s.cfg.duration / time.Duration(s.cfg.orders))
		if delay := time.Until(releaseAt); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-s.ctx.Done():
				timer.Stop()
				wg.Wait()
				return
			case <-timer.C:
			}
		}
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			s.createAndPayOrder(index)
		}(i)
	}
	wg.Wait()
}

func (s *simulator) createAndPayOrder(index int) {
	customer := s.customers[s.random.intn(len(s.customers))]
	restaurant := s.restaurants[s.random.intn(len(s.restaurants))]
	createBody, _ := json.Marshal(map[string]any{
		"restaurant_id": restaurant.ID,
		"items": []map[string]any{
			{"name": "Masala dosa", "qty": 1 + s.random.intn(3), "price": 9000 + s.random.intn(7000)},
			{"name": "Filter coffee", "qty": 1 + s.random.intn(2), "price": 2500 + s.random.intn(1500)},
		},
		"prep_minutes": 5 + s.random.intn(16),
		"drop":         s.randomPoint(s.cfg.origin, s.cfg.radiusKM),
	})
	key := fmt.Sprintf("sim-%d-%d-%d", s.cfg.seed, time.Now().UnixNano(), index)
	var order orderResponse
	status, err := s.request(s.ctx, http.MethodPost, "/api/orders", customer.Token, createBody,
		map[string]string{"Idempotency-Key": key}, &order)
	if err != nil || status != http.StatusCreated {
		s.addError(fmt.Sprintf("create order %d returned HTTP %d: %v", index, status, err))
		return
	}
	if order.ID == "" {
		s.addError(fmt.Sprintf("create order %d returned an empty id", index))
		return
	}
	createdAt := time.Now()
	state := &orderState{response: order, customer: customer, restaurant: restaurant, createdAt: createdAt}
	s.mu.Lock()
	s.orders[order.ID] = state
	s.mu.Unlock()
	s.created.Add(1)

	if s.trackIDs[index] {
		tracker := &trackedOrder{}
		s.mu.Lock()
		s.tracked[order.ID] = tracker
		s.mu.Unlock()
		go s.trackOrder(order.ID, customer, tracker)
	}

	if s.random.float64() < 0.05 {
		s.mu.Lock()
		s.duplicateCreateExpected++
		s.mu.Unlock()
		var duplicate orderResponse
		duplicateStatus, duplicateErr := s.request(s.ctx, http.MethodPost, "/api/orders", customer.Token, createBody,
			map[string]string{"Idempotency-Key": key}, &duplicate)
		s.mu.Lock()
		if duplicateErr == nil && duplicateStatus == http.StatusCreated && duplicate.ID == order.ID {
			s.duplicateCreatePassed++
		}
		s.mu.Unlock()
		if duplicateErr != nil || duplicateStatus != http.StatusCreated || duplicate.ID != order.ID {
			s.addError(fmt.Sprintf("duplicate create for %s was not an identical replay (HTTP %d)", order.ID, duplicateStatus))
		}
	}

	eventID := fmt.Sprintf("sim-payment-%d-%d-%d", s.cfg.seed, s.started.UnixNano(), index)
	webhookBody, _ := json.Marshal(map[string]any{
		"id": eventID, "type": "payment.succeeded",
		"data": map[string]any{"order_id": order.ID, "amount": order.Total},
	})
	signature := payments.Sign(s.cfg.secret, time.Now().Unix(), webhookBody)
	var webhookResult map[string]string
	webhookStatus, webhookErr := s.request(s.ctx, http.MethodPost, "/api/payments/webhook", "", webhookBody,
		map[string]string{"X-Signature": signature}, &webhookResult)
	if webhookErr != nil || webhookStatus != http.StatusOK || webhookResult["status"] != "processed" {
		s.addError(fmt.Sprintf("payment webhook for %s returned HTTP %d, status %q: %v", order.ID, webhookStatus, webhookResult["status"], webhookErr))
		return
	}
	if s.random.float64() < 0.05 {
		s.mu.Lock()
		s.duplicateWebhookExpected++
		s.mu.Unlock()
		signature := payments.Sign(s.cfg.secret, time.Now().Unix(), webhookBody)
		var duplicateResult map[string]string
		duplicateStatus, duplicateErr := s.request(s.ctx, http.MethodPost, "/api/payments/webhook", "", webhookBody,
			map[string]string{"X-Signature": signature}, &duplicateResult)
		ok := duplicateErr == nil && duplicateStatus == http.StatusOK && duplicateResult["status"] == "duplicate"
		s.mu.Lock()
		if ok {
			s.duplicateWebhookPassed++
		}
		s.mu.Unlock()
		if !ok {
			s.addError(fmt.Sprintf("duplicate webhook for %s returned HTTP %d/status %q", order.ID, duplicateStatus, duplicateResult["status"]))
		}
	}

	if !s.wait(s.random.duration(time.Second, 5*time.Second)) {
		return
	}
	var ready orderResponse
	readyBody, _ := json.Marshal(map[string]string{"status": "READY"})
	readyStatus, readyErr := s.request(s.ctx, http.MethodPost, "/api/orders/"+order.ID+"/status",
		restaurant.Token, readyBody, nil, &ready)
	if readyErr != nil || readyStatus != http.StatusOK {
		s.addError(fmt.Sprintf("mark %s READY returned HTTP %d: %v", order.ID, readyStatus, readyErr))
		return
	}
	readyAt := time.Now()
	if ready.ReadyAt != nil {
		readyAt = *ready.ReadyAt
	}
	s.mu.Lock()
	state.readyAt = readyAt
	state.response = ready
	s.mu.Unlock()
}

func (s *simulator) chooseTrackedOrders() {
	indices := make([]int, s.cfg.orders)
	for i := range indices {
		indices[i] = i
	}
	s.random.mu.Lock()
	s.random.r.Shuffle(len(indices), func(i, j int) { indices[i], indices[j] = indices[j], indices[i] })
	s.random.mu.Unlock()
	count := min(10, len(indices))
	for _, index := range indices[:count] {
		s.trackIDs[index] = true
	}
}

func (s *simulator) runRider(rider *riderState) {
	pingTimer := time.NewTimer(0)
	defer pingTimer.Stop()
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	sample := time.NewTicker(5 * time.Second)
	defer sample.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-pingTimer.C:
			s.pingRider(rider)
			pingTimer.Reset(5*time.Second + s.random.duration(0, time.Second))
		case <-poll.C:
			s.pollOffers(rider)
		case <-sample.C:
			s.sampleRider(rider)
		}
	}
}

func (s *simulator) pingRider(rider *riderState) {
	rider.mu.Lock()
	target, hasTask := rider.target()
	position := rider.position
	if hasTask {
		position = stepTowards(position, target, 0.25)
	} else {
		position = stepTowards(position, s.randomPoint(position, 0.04), 0.01)
	}
	rider.position = position
	rider.mu.Unlock()
	body, _ := json.Marshal(position)
	status, err := s.request(s.ctx, http.MethodPost, "/api/riders/"+rider.ID+"/location",
		rider.Token, body, nil, nil)
	if err == nil && status == http.StatusOK {
		s.pings.Add(1)
	} else {
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("rider %s ping returned HTTP %d: %v", rider.ID, status, err))
	}
}

func (r *riderState) target() (point, bool) {
	for _, task := range r.tasks {
		if task.stage == "TO_DROPOFF" {
			return task.drop, true
		}
		return task.pickup, true
	}
	return point{}, false
}

func (s *simulator) pollOffers(rider *riderState) {
	var response offersResponse
	status, err := s.request(s.ctx, http.MethodGet, "/api/riders/"+rider.ID+"/offers",
		rider.Token, nil, nil, &response)
	if err != nil || status != http.StatusOK {
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("rider %s offers returned HTTP %d: %v", rider.ID, status, err))
		return
	}
	for _, pending := range response.Offers {
		rider.mu.Lock()
		decision, seen := rider.decisions[pending.ID]
		createdDecision := false
		if !seen {
			action := "accept"
			roll := s.random.float64()
			if roll < 0.10 {
				action = "ignore"
			} else if roll < 0.15 {
				action = "late"
			}
			decision = offerDecision{action: action, at: time.Now()}
			rider.decisions[pending.ID] = decision
			createdDecision = true
			if action == "late" {
				s.mu.Lock()
				s.lateAcceptExpected++
				s.mu.Unlock()
			} else if action == "ignore" {
				s.mu.Lock()
				s.ignoredExpected++
				s.mu.Unlock()
			}
		}
		rider.mu.Unlock()
		s.recordOfferVisible(pending.OrderID)
		if createdDecision && decision.action == "late" {
			go func() {
				if s.wait(time.Until(decision.at.Add(35 * time.Second))) {
					s.acceptOffer(rider, pending, true)
				}
			}()
		}
		if decision.action == "ignore" {
			continue
		}
		if decision.action == "late" {
			continue
		}
		if time.Since(decision.at) < 500*time.Millisecond {
			continue
		}
		s.acceptOffer(rider, pending, false)
	}
	s.expireIgnored(rider)
}

func (s *simulator) expireIgnored(rider *riderState) {
	rider.mu.Lock()
	defer rider.mu.Unlock()
	for id, decision := range rider.decisions {
		if decision.action == "ignore" && time.Since(decision.at) >= 35*time.Second {
			delete(rider.decisions, id)
			s.offersExpired.Add(1)
			s.mu.Lock()
			s.ignoredExpired++
			s.mu.Unlock()
		}
		if decision.action == "late" && time.Since(decision.at) >= 40*time.Second {
			delete(rider.decisions, id)
		}
	}
}

func (s *simulator) acceptOffer(rider *riderState, pending offer, late bool) {
	if late {
		// Reserve capacity before the HTTP call so concurrent polls cannot oversubscribe the rider.
		rider.mu.Lock()
		decision := rider.decisions[pending.ID]
		if decision.action != "late" || time.Since(decision.at) < 35*time.Second {
			rider.mu.Unlock()
			return
		}
		delete(rider.decisions, pending.ID)
		rider.mu.Unlock()
		s.acceptAttempts.Add(1)
		status, body, err := s.rawRequest(s.ctx, http.MethodPost,
			"/api/riders/"+rider.ID+"/offers/"+pending.ID+"/accept", rider.Token, nil, nil)
		var apiErr struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &apiErr)
		ok := err == nil && status == http.StatusConflict && apiErr.Error.Code == "OFFER_EXPIRED"
		s.mu.Lock()
		if ok {
			s.lateAcceptPassed++
		}
		s.mu.Unlock()
		if ok {
			s.offersExpired.Add(1)
		} else {
			if !shouldRecordWorkflowError(s.ctx, err) {
				return
			}
			s.addError(fmt.Sprintf("late accept %s returned HTTP %d/code %s: %v", pending.ID, status, apiErr.Error.Code, err))
		}
		return
	}

	rider.mu.Lock()
	decision := rider.decisions[pending.ID]
	if decision.action != "accept" || time.Since(decision.at) < 500*time.Millisecond ||
		rider.active+rider.reserved >= rider.Capacity {
		rider.mu.Unlock()
		return
	}
	delete(rider.decisions, pending.ID)
	rider.reserved++
	rider.mu.Unlock()

	if !s.wait(s.random.duration(0, 2500*time.Millisecond)) {
		rider.mu.Lock()
		rider.reserved--
		rider.mu.Unlock()
		return
	}
	s.acceptAttempts.Add(1)
	status, body, err := s.rawRequest(s.ctx, http.MethodPost,
		"/api/riders/"+rider.ID+"/offers/"+pending.ID+"/accept", rider.Token, nil, nil)
	var accepted struct {
		OrderID string `json:"order_id"`
	}
	_ = json.Unmarshal(body, &accepted)
	rider.mu.Lock()
	rider.reserved--
	if err == nil && status == http.StatusOK {
		rider.active++
		if rider.active > rider.Capacity {
			s.mu.Lock()
			s.loadViolation = true
			s.loadViolationDetails = append(s.loadViolationDetails,
				fmt.Sprintf("rider %s client-side load %d exceeded capacity %d", rider.ID, rider.active, rider.Capacity))
			s.mu.Unlock()
		}
		if orderData, ok := s.orderData(pending.OrderID); ok {
			rider.tasks[pending.OrderID] = &riderTask{
				orderID: pending.OrderID, pickup: orderData.Pickup, drop: orderData.Drop, stage: "TO_PICKUP",
			}
		}
	}
	rider.mu.Unlock()
	if err != nil || status != http.StatusOK {
		if status == http.StatusConflict {
			var apiErr struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal(body, &apiErr)
			if apiErr.Error.Code == "OFFER_EXPIRED" {
				s.offersExpired.Add(1)
				return
			}
		}
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("accept offer %s returned HTTP %d: %v", pending.ID, status, err))
		return
	}
	if accepted.OrderID != pending.OrderID {
		if !shouldRecordWorkflowError(s.ctx, nil) {
			return
		}
		s.addError(fmt.Sprintf("accept response order %q differs from offer %q", accepted.OrderID, pending.OrderID))
	}
	s.recordAccepted(pending.OrderID, rider.ID)
	s.acceptSuccess.Add(1)
	s.ridersUsed.Store(rider.ID, struct{}{})
	s.deliveryWG.Add(1)
	go s.deliverOrder(rider, pending.OrderID)
}

func (s *simulator) deliverOrder(rider *riderState, orderID string) {
	defer s.deliveryWG.Done()
	orderData, ok := s.orderData(orderID)
	if !ok {
		if !shouldRecordWorkflowError(s.ctx, nil) {
			return
		}
		s.addError("accepted order missing from simulator state: " + orderID)
		return
	}
	if !s.wait(s.travelDuration(rider, orderData.Pickup)) {
		return
	}
	body, _ := json.Marshal(map[string]string{"status": "PICKED_UP"})
	var response orderResponse
	status, err := s.request(s.ctx, http.MethodPost, "/api/orders/"+orderID+"/status",
		rider.Token, body, nil, &response)
	if err != nil || status != http.StatusOK {
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("mark %s PICKED_UP returned HTTP %d: %v", orderID, status, err))
		return
	}
	s.mu.Lock()
	if state := s.orders[orderID]; state != nil {
		state.response = response
	}
	s.mu.Unlock()
	rider.mu.Lock()
	if task := rider.tasks[orderID]; task != nil {
		task.stage = "TO_DROPOFF"
	}
	rider.mu.Unlock()
	if !s.wait(s.travelDuration(rider, orderData.Drop)) {
		return
	}
	body, _ = json.Marshal(map[string]string{"status": "DELIVERED"})
	status, err = s.request(s.ctx, http.MethodPost, "/api/orders/"+orderID+"/status",
		rider.Token, body, nil, &response)
	if err != nil || status != http.StatusOK {
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("mark %s DELIVERED returned HTTP %d: %v", orderID, status, err))
		return
	}
	deliveredAt := time.Now()
	if response.DeliveredAt != nil {
		deliveredAt = *response.DeliveredAt
	}
	s.mu.Lock()
	state := s.orders[orderID]
	if state != nil {
		state.deliveredAt = deliveredAt
		state.response = response
		s.deliveryTimes = append(s.deliveryTimes, deliveredAt.Sub(state.createdAt).Seconds())
	}
	s.mu.Unlock()
	s.delivered.Add(1)
	rider.mu.Lock()
	delete(rider.tasks, orderID)
	rider.active--
	rider.mu.Unlock()
}

func (s *simulator) travelDuration(rider *riderState, destination point) time.Duration {
	rider.mu.Lock()
	position := rider.position
	rider.mu.Unlock()
	distance := distanceKM(position, destination)
	// Keep simulated travel realistic while ensuring location pings visibly advance the rider.
	return time.Duration(distance / 0.05 * float64(time.Second))
}

func (s *simulator) recordOfferVisible(orderID string) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.orders[orderID]
	if state != nil && !state.offerSeen && !state.readyAt.IsZero() {
		state.offerSeen = true
		s.latencies = append(s.latencies, now.Sub(state.readyAt).Seconds())
	}
}

func (s *simulator) sampleRider(rider *riderState) {
	var response riderResponse
	status, err := s.request(s.ctx, http.MethodGet, "/api/riders/"+rider.ID, rider.Token, nil, nil, &response)
	if err != nil || status != http.StatusOK {
		if !shouldRecordWorkflowError(s.ctx, err) {
			return
		}
		s.addError(fmt.Sprintf("sample rider %s returned HTTP %d: %v", rider.ID, status, err))
		return
	}
	if response.Load > response.Capacity {
		s.mu.Lock()
		s.loadViolation = true
		s.loadViolationDetails = append(s.loadViolationDetails,
			fmt.Sprintf("rider %s sampled server load %d exceeded capacity %d", rider.ID, response.Load, response.Capacity))
		s.mu.Unlock()
	}
}

func (s *simulator) trackOrder(orderID string, customer actor, tracker *trackedOrder) {
	request, err := http.NewRequestWithContext(s.ctx, http.MethodGet,
		strings.TrimRight(s.cfg.url, "/")+"/api/orders/"+orderID+"/track", nil)
	if err != nil {
		if shouldRecordWorkflowError(s.ctx, err) {
			s.addError("create tracking request: " + err.Error())
		}
		return
	}
	request.Header.Set("Authorization", "Bearer "+customer.Token)
	response, err := s.client.Do(request)
	if err != nil {
		if shouldRecordWorkflowError(s.ctx, err) {
			s.addError(fmt.Sprintf("track order %s: %v", orderID, err))
		}
		return
	}
	defer response.Body.Close()
	s.countResponse(response.StatusCode)
	if response.StatusCode != http.StatusOK {
		if !shouldRecordWorkflowError(s.ctx, nil) {
			return
		}
		s.addError(fmt.Sprintf("track order %s returned HTTP %d", orderID, response.StatusCode))
		return
	}
	scanner := bufio.NewScanner(response.Body)
	eventName := ""
	data := ""
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event: ") {
			eventName = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		} else if line == "" && eventName != "" {
			tracker.mu.Lock()
			switch eventName {
			case "status":
				tracker.statusEvents++
				var event statusEvent
				if json.Unmarshal([]byte(data), &event) == nil && event.Status == "DELIVERED" {
					tracker.endedDelivered = true
				}
			case "rider_location":
				tracker.locationEvents++
			case "eta":
				tracker.etaEvents++
			}
			tracker.mu.Unlock()
			eventName, data = "", ""
		}
	}
	if err := scanner.Err(); err != nil && shouldRecordWorkflowError(s.ctx, err) {
		s.addError(fmt.Sprintf("read tracking stream %s: %v", orderID, err))
	}
	tracker.mu.Lock()
	tracker.closed = true
	tracker.mu.Unlock()
}

func (s *simulator) awaitDelivery() {
	deadline := time.NewTimer(time.Until(s.started.Add(s.cfg.duration + 3*time.Minute)))
	defer deadline.Stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		created := len(s.orders)
		s.mu.Unlock()
		if created == s.cfg.orders && int(s.delivered.Load()) >= created {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-deadline.C:
			s.cancel()
			return
		case <-ticker.C:
		}
	}
}

func (s *simulator) awaitTracking() {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		done := true
		for _, tracked := range s.tracked {
			tracked.mu.Lock()
			if !tracked.closed || !tracked.endedDelivered {
				done = false
			}
			tracked.mu.Unlock()
		}
		s.mu.Unlock()
		if done {
			return
		}
		select {
		case <-deadline.C:
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s *simulator) awaitOfferExpiries() {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		s.mu.Lock()
		done := s.lateAcceptPassed == s.lateAcceptExpected && s.ignoredExpired == s.ignoredExpected
		s.mu.Unlock()
		if done || s.ctx.Err() != nil {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *simulator) orderData(id string) (orderResponse, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.orders[id]
	if !ok {
		return orderResponse{}, false
	}
	return state.response, true
}

func (s *simulator) recordAccepted(orderID, riderID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.acceptedBy[orderID]; ok && existing != riderID {
		s.acceptViolationDetails = append(s.acceptViolationDetails,
			fmt.Sprintf("order %s accepted by riders %s and %s", orderID, existing, riderID))
	}
	s.acceptedBy[orderID] = riderID
}

func (s *simulator) request(ctx context.Context, method, path, token string, body []byte, headers map[string]string, out any) (int, error) {
	status, responseBody, err := s.rawRequest(ctx, method, path, token, body, headers)
	if err != nil {
		return status, err
	}
	if out != nil && len(responseBody) > 0 {
		if err := json.Unmarshal(responseBody, out); err != nil {
			return status, fmt.Errorf("decode HTTP response: %w", err)
		}
	}
	return status, nil
}

func (s *simulator) rawRequest(ctx context.Context, method, path, token string, body []byte, headers map[string]string) (int, []byte, error) {
	var requestBody io.Reader
	if body != nil {
		requestBody = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.cfg.url, "/")+path, requestBody)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := s.client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	s.countResponse(response.StatusCode)
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, responseBody, nil
}

func (s *simulator) countResponse(status int) {
	if status >= 500 {
		s.responses5xx.Add(1)
	}
	if status == http.StatusTooManyRequests {
		s.responses429.Add(1)
	}
}

func (s *simulator) wait(duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-s.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (s *simulator) addError(message string) {
	s.mu.Lock()
	s.workflowErrors = append(s.workflowErrors, message)
	s.mu.Unlock()
}

func shouldRecordWorkflowError(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !errors.Is(err, context.Canceled)
}

func (s *simulator) randomPoint(center point, radiusKM float64) point {
	distance := radiusKM * math.Sqrt(s.random.float64())
	angle := 2 * math.Pi * s.random.float64()
	lat := center.Lat + distance*math.Cos(angle)/111.32
	cosLatitude := math.Cos(center.Lat * math.Pi / 180)
	if math.Abs(cosLatitude) < 1e-6 {
		cosLatitude = math.Copysign(1e-6, cosLatitude)
	}
	lng := center.Lng + distance*math.Sin(angle)/(111.32*cosLatitude)
	return point{Lat: lat, Lng: lng}
}

func stepTowards(current, target point, maxKM float64) point {
	distance := distanceKM(current, target)
	if distance == 0 {
		return target
	}
	if maxKM <= 0 {
		return current
	}
	if distance <= maxKM {
		return target
	}
	lat1, lat2 := current.Lat*math.Pi/180, target.Lat*math.Pi/180
	deltaLng := (target.Lng - current.Lng) * math.Pi / 180
	y := math.Sin(deltaLng) * math.Cos(lat2)
	x := math.Cos(lat1)*math.Sin(lat2) - math.Sin(lat1)*math.Cos(lat2)*math.Cos(deltaLng)
	bearing := math.Atan2(y, x)
	angularDistance := maxKM / 6371.0
	newLat := math.Asin(math.Sin(lat1)*math.Cos(angularDistance) +
		math.Cos(lat1)*math.Sin(angularDistance)*math.Cos(bearing))
	newLng := current.Lng*math.Pi/180 + math.Atan2(
		math.Sin(bearing)*math.Sin(angularDistance)*math.Cos(lat1),
		math.Cos(angularDistance)-math.Sin(lat1)*math.Sin(newLat),
	)
	return point{Lat: newLat * 180 / math.Pi, Lng: math.Mod(newLng*180/math.Pi+540, 360) - 180}
}

func distanceKM(a, b point) float64 {
	lat1, lat2 := a.Lat*math.Pi/180, b.Lat*math.Pi/180
	dLat := lat2 - lat1
	dLng := (b.Lng - a.Lng) * math.Pi / 180
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(lat1)*math.Cos(lat2)*math.Sin(dLng/2)*math.Sin(dLng/2)
	return 6371 * 2 * math.Atan2(math.Sqrt(h), math.Sqrt(1-h))
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	if p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[len(sorted)-1]
	}
	index := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[index]
}

func (s *simulator) report() (string, bool) {
	s.mu.Lock()
	orders := make([]*orderState, 0, len(s.orders))
	for _, state := range s.orders {
		orders = append(orders, state)
	}
	latencies := append([]float64(nil), s.latencies...)
	deliveryTimes := append([]float64(nil), s.deliveryTimes...)
	acceptViolationDetails := append([]string(nil), s.acceptViolationDetails...)
	loadViolation := s.loadViolation
	loadViolationDetails := append([]string(nil), s.loadViolationDetails...)
	duplicateCreateExpected := s.duplicateCreateExpected
	duplicateCreatePassed := s.duplicateCreatePassed
	duplicateWebhookExpected := s.duplicateWebhookExpected
	duplicateWebhookPassed := s.duplicateWebhookPassed
	lateAcceptExpected := s.lateAcceptExpected
	lateAcceptPassed := s.lateAcceptPassed
	workflowErrors := append([]string(nil), s.workflowErrors...)
	tracked := make(map[string]*trackedOrder, len(s.tracked))
	for id, result := range s.tracked {
		tracked[id] = result
	}
	s.mu.Unlock()

	stuck := make([]string, 0)
	for _, state := range orders {
		if state.response.Status != "DELIVERED" && state.deliveredAt.IsZero() {
			age := time.Since(state.createdAt).Round(time.Second)
			stuck = append(stuck, fmt.Sprintf("%s (%s, age %s)", state.response.ID, state.response.Status, age))
		}
	}
	uniqueRiders := 0
	s.ridersUsed.Range(func(_, _ any) bool {
		uniqueRiders++
		return true
	})
	elapsed := time.Since(s.started).Seconds()
	pingsPerSecond := 0.0
	if elapsed > 0 {
		pingsPerSecond = float64(s.pings.Load()) / elapsed
	}
	accepted := s.acceptSuccess.Load()
	attempts := s.acceptAttempts.Load()
	acceptRate := 0.0
	if attempts > 0 {
		acceptRate = float64(accepted) / float64(attempts) * 100
	}

	var b strings.Builder
	fmt.Fprintln(&b, "| Metric | Result |")
	fmt.Fprintln(&b, "|---|---:|")
	fmt.Fprintf(&b, "| Orders created / delivered / stuck | %d / %d / %d |\n", len(orders), s.delivered.Load(), len(stuck))
	if len(stuck) > 0 {
		fmt.Fprintf(&b, "| Stuck order details | %s |\n", strings.Join(stuck, "; "))
	}
	fmt.Fprintf(&b, "| Riders used | %d |\n", uniqueRiders)
	if len(acceptViolationDetails) > 0 {
		fmt.Fprintf(&b, "| Double-accept details | %s |\n", strings.Join(acceptViolationDetails, "; "))
	}
	if len(loadViolationDetails) > 0 {
		fmt.Fprintf(&b, "| Load violation details | %s |\n", strings.Join(loadViolationDetails, "; "))
	}
	fmt.Fprintf(&b, "| Dispatch latency p50 / p95 / max (s) | %.2f / %.2f / %.2f |\n",
		percentile(latencies, .50), percentile(latencies, .95), maxValue(latencies))
	fmt.Fprintf(&b, "| End-to-end delivery p50 / p95 (s) | %.2f / %.2f |\n",
		percentile(deliveryTimes, .50), percentile(deliveryTimes, .95))
	fmt.Fprintf(&b, "| Accept success rate | %d / %d (%.1f%%) |\n", accepted, attempts, acceptRate)
	fmt.Fprintf(&b, "| Offers expired | %d |\n", s.offersExpired.Load())
	fmt.Fprintf(&b, "| Pings per second achieved | %.2f |\n", pingsPerSecond)
	totalETAEvents := 0
	for _, result := range tracked {
		result.mu.Lock()
		totalETAEvents += result.etaEvents
		result.mu.Unlock()
	}
	averageETAEvents := 0.0
	if len(tracked) > 0 {
		averageETAEvents = float64(totalETAEvents) / float64(len(tracked))
	}
	fmt.Fprintf(&b, "| Average ETA events per tracked order | %.2f |\n", averageETAEvents)
	for id, result := range tracked {
		result.mu.Lock()
		fmt.Fprintf(&b, "| %s | %d ETA, %d status, %d rider_location; ended DELIVERED=%t |\n",
			id, result.etaEvents, result.statusEvents, result.locationEvents, result.endedDelivered)
		result.mu.Unlock()
	}
	fmt.Fprintf(&b, "| 5xx responses | %d |\n", s.responses5xx.Load())
	fmt.Fprintf(&b, "| 429 responses | %d |\n", s.responses429.Load())
	fmt.Fprintln(&b, "\n| Invariant | Result |")
	fmt.Fprintln(&b, "|---|---|")
	checks := []struct {
		name string
		ok   bool
	}{
		{"No order accepted by two riders", len(acceptViolationDetails) == 0},
		{"Rider load never exceeded capacity", !loadViolation},
		{"Every order reached DELIVERED", len(stuck) == 0 && len(orders) == s.cfg.orders},
		{"Duplicate creates replayed the same order id", duplicateCreatePassed == duplicateCreateExpected},
		{"Duplicate webhooks returned duplicate", duplicateWebhookPassed == duplicateWebhookExpected},
		{"Late accepts returned 409 OFFER_EXPIRED", lateAcceptPassed == lateAcceptExpected},
		{"Tracking streams ended on DELIVERED", len(tracked) == min(10, s.cfg.orders) && allTrackingDelivered(tracked)},
		{"Zero 5xx responses", s.responses5xx.Load() == 0},
		{"Zero 429 responses", s.responses429.Load() == 0},
		{"No workflow errors", len(workflowErrors) == 0},
	}
	passed := true
	for _, check := range checks {
		result := "PASS"
		if !check.ok {
			result, passed = "FAIL", false
		}
		fmt.Fprintf(&b, "| %s | %s |\n", check.name, result)
	}
	if len(workflowErrors) > 0 {
		fmt.Fprintln(&b, "\nWorkflow errors:")
		for _, message := range workflowErrors {
			fmt.Fprintf(&b, "- %s\n", message)
		}
	}
	return b.String(), passed
}

func allTrackingDelivered(tracked map[string]*trackedOrder) bool {
	if len(tracked) == 0 {
		return false
	}
	for _, result := range tracked {
		result.mu.Lock()
		delivered := result.endedDelivered && result.closed
		result.mu.Unlock()
		if !delivered {
			return false
		}
	}
	return true
}

func maxValue(values []float64) float64 {
	maximum := 0.0
	for _, value := range values {
		if value > maximum {
			maximum = value
		}
	}
	return maximum
}
