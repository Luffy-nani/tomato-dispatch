package tracking

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	orderChannelPrefix = "order:"
	maxViewersPerOrder = 50
	maxViewersPerHub   = 5000
	viewerBufferSize   = 32
)

var errHubCapacity = errors.New("tracking connection capacity reached")

type PubSubMessage struct {
	Data        []byte
	Reconnected bool
}

type PubSub interface {
	Messages() <-chan PubSubMessage
	Close() error
}

type Subscriber interface {
	Subscribe(context.Context, string) (PubSub, error)
}

type RedisSubscriber struct {
	client redis.UniversalClient
}

func NewRedisSubscriber(client redis.UniversalClient) *RedisSubscriber {
	return &RedisSubscriber{client: client}
}

func (s *RedisSubscriber) Subscribe(ctx context.Context, channel string) (PubSub, error) {
	subscription := s.client.Subscribe(ctx, channel)
	if _, err := subscription.Receive(ctx); err != nil {
		_ = subscription.Close()
		return nil, err
	}
	subCtx, cancel := context.WithCancel(ctx)
	result := &redisPubSub{events: make(chan PubSubMessage, viewerBufferSize), cancel: cancel, active: subscription}
	go result.read(subCtx, subscription)
	return result, nil
}

type redisPubSub struct {
	events chan PubSubMessage
	cancel context.CancelFunc
	once   sync.Once
	mu     sync.Mutex
	active *redis.PubSub
}

func (s *redisPubSub) Messages() <-chan PubSubMessage {
	return s.events
}

func (s *redisPubSub) Close() error {
	s.once.Do(func() {
		s.cancel()
		s.mu.Lock()
		if s.active != nil {
			_ = s.active.Close()
		}
		s.mu.Unlock()
	})
	return nil
}

func (s *redisPubSub) read(ctx context.Context, subscription *redis.PubSub) {
	defer close(s.events)
	defer func() { _ = subscription.Close() }()
	messages := subscription.ChannelWithSubscriptions(
		redis.WithChannelSize(viewerBufferSize),
		redis.WithChannelHealthCheckInterval(3*time.Second),
	)
	for {
		select {
		case <-ctx.Done():
			return
		case incoming, ok := <-messages:
			if !ok {
				return
			}
			switch message := incoming.(type) {
			case *redis.Message:
				sendLatest(s.events, PubSubMessage{Data: []byte(message.Payload)})
			case *redis.Subscription:
				if message.Kind == "subscribe" {
					sendLatest(s.events, PubSubMessage{Reconnected: true})
				}
			}
		}
	}
}

type Viewer struct {
	hub    *Hub
	order  string
	events chan PubSubMessage
	once   sync.Once
}

func (v *Viewer) Messages() <-chan PubSubMessage {
	return v.events
}

func (v *Viewer) Close() {
	v.once.Do(func() { v.hub.unsubscribe(v.order, v) })
}

type topic struct {
	cancel  context.CancelFunc
	pubsub  PubSub
	viewers map[*Viewer]struct{}
}

type Hub struct {
	subscriber Subscriber
	mu         sync.Mutex
	topics     map[string]*topic
	viewers    int
	closed     bool
}

func NewHub(subscriber Subscriber) *Hub {
	return &Hub{subscriber: subscriber, topics: make(map[string]*topic)}
}

func (h *Hub) Subscribe(ctx context.Context, orderID string) (*Viewer, error) {
	return h.subscribe(ctx, orderID, maxViewersPerHub)
}

func (h *Hub) SubscribeOrder(ctx context.Context, orderID string) (*Viewer, error) {
	return h.subscribe(ctx, orderID, maxViewersPerOrder)
}

func (h *Hub) subscribe(ctx context.Context, orderID string, perOrderLimit int) (*Viewer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.viewers >= maxViewersPerHub {
		return nil, errHubCapacity
	}
	current := h.topics[orderID]
	if current != nil && len(current.viewers) >= perOrderLimit {
		return nil, errHubCapacity
	}
	viewer := &Viewer{hub: h, order: orderID, events: make(chan PubSubMessage, viewerBufferSize)}
	if current == nil {
		topicCtx, cancel := context.WithCancel(context.Background())
		pubsub, err := h.subscriber.Subscribe(topicCtx, orderChannelPrefix+orderID)
		if err != nil {
			cancel()
			return nil, err
		}
		current = &topic{cancel: cancel, pubsub: pubsub, viewers: make(map[*Viewer]struct{})}
		h.topics[orderID] = current
		go h.forward(topicCtx, orderID, current)
	}
	current.viewers[viewer] = struct{}{}
	h.viewers++
	return viewer, nil
}

func (h *Hub) forward(ctx context.Context, orderID string, current *topic) {
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-current.pubsub.Messages():
			if !ok {
				return
			}
			h.mu.Lock()
			for viewer := range current.viewers {
				sendLatest(viewer.events, message)
			}
			h.mu.Unlock()
		}
	}
}

func (h *Hub) unsubscribe(orderID string, viewer *Viewer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	current := h.topics[orderID]
	if current == nil {
		return
	}
	if _, exists := current.viewers[viewer]; !exists {
		return
	}
	delete(current.viewers, viewer)
	h.viewers--
	close(viewer.events)
	if len(current.viewers) == 0 {
		delete(h.topics, orderID)
		current.cancel()
		_ = current.pubsub.Close()
	}
}

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for orderID, current := range h.topics {
		delete(h.topics, orderID)
		current.cancel()
		_ = current.pubsub.Close()
		for viewer := range current.viewers {
			close(viewer.events)
		}
	}
	h.viewers = 0
}

func (h *Hub) SubscriberCount(orderID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if current := h.topics[orderID]; current != nil {
		return len(current.viewers)
	}
	return 0
}

func sendLatest(events chan PubSubMessage, message PubSubMessage) {
	select {
	case events <- message:
		return
	default:
	}
	select {
	case <-events:
	default:
	}
	select {
	case events <- message:
	default:
	}
}
