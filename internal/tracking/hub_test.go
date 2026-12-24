package tracking

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeSubscriber struct {
	mu            sync.Mutex
	subscriptions int
	pubsub        *fakePubSub
}

func (s *fakeSubscriber) Subscribe(_ context.Context, _ string) (PubSub, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.subscriptions++
	if s.pubsub == nil {
		s.pubsub = &fakePubSub{events: make(chan PubSubMessage, 1024)}
	}
	return s.pubsub, nil
}

type fakePubSub struct {
	events chan PubSubMessage
	once   sync.Once
}

func (p *fakePubSub) Messages() <-chan PubSubMessage { return p.events }

func (p *fakePubSub) Close() error {
	p.once.Do(func() { close(p.events) })
	return nil
}

func TestHubSharesSubscriptionAndDropsForSlowViewer(t *testing.T) {
	subscriber := &fakeSubscriber{}
	hub := NewHub(subscriber)
	defer hub.Close()

	viewers := make([]*Viewer, 100)
	for i := range viewers {
		viewer, err := hub.Subscribe(context.Background(), "order-1")
		if err != nil {
			t.Fatalf("subscribe viewer %d: %v", i, err)
		}
		viewers[i] = viewer
	}
	defer func() {
		for _, viewer := range viewers {
			viewer.Close()
		}
	}()

	if subscriber.subscriptions != 1 {
		t.Fatalf("Redis subscriptions = %d, want 1", subscriber.subscriptions)
	}
	if got := hub.SubscriberCount("order-1"); got != len(viewers) {
		t.Fatalf("viewer count = %d, want %d", got, len(viewers))
	}
	for i := range 100 {
		subscriber.pubsub.events <- PubSubMessage{Data: []byte(fmt.Sprint(i))}
	}

	latestReceived := false
	deadline := time.After(time.Second)
	for !latestReceived {
		select {
		case message := <-viewers[0].Messages():
			if string(message.Data) == "99" {
				latestReceived = true
			}
		case <-deadline:
			t.Fatal("fast viewer did not receive the latest message")
		}
	}
	for {
		select {
		case message := <-viewers[1].Messages():
			if string(message.Data) == "99" {
				goto receivedLatest
			}
		case <-deadline:
			t.Fatal("slow viewer did not receive the latest message")
		}
	}

receivedLatest:
	for _, viewer := range viewers {
		viewer.Close()
	}
	if got := hub.SubscriberCount("order-1"); got != 0 {
		t.Fatalf("viewer count after cleanup = %d, want 0", got)
	}
	if _, ok := <-subscriber.pubsub.events; ok {
		t.Fatal("Redis subscription remained open after final viewer left")
	}
}

func TestHubForwardsReconnectNotifications(t *testing.T) {
	subscriber := &fakeSubscriber{}
	hub := NewHub(subscriber)
	defer hub.Close()
	viewer, err := hub.Subscribe(context.Background(), "order-1")
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()

	subscriber.pubsub.events <- PubSubMessage{Reconnected: true}
	select {
	case message := <-viewer.Messages():
		if !message.Reconnected {
			t.Fatalf("reconnect message = %+v, want reconnect marker", message)
		}
	case <-time.After(time.Second):
		t.Fatal("viewer did not receive reconnect marker")
	}
}

func TestHubEnforcesEndpointPerOrderLimit(t *testing.T) {
	hub := NewHub(&fakeSubscriber{})
	defer hub.Close()
	for range maxViewersPerOrder {
		if _, err := hub.SubscribeOrder(context.Background(), "order-1"); err != nil {
			t.Fatalf("subscribe within per-order capacity: %v", err)
		}
	}
	if _, err := hub.SubscribeOrder(context.Background(), "order-1"); err != errHubCapacity {
		t.Fatalf("subscribe over per-order capacity error = %v, want capacity error", err)
	}
}
