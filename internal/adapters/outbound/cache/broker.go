package cache

import (
	"context"
	"encoding/json"
	"sync"

	goredis "github.com/redis/go-redis/v9"

	"github.com/Orang2-BU/pantara-back/internal/application/port"
)

const redisEventsChannel = "pantara:events:v1"

// EventBroker fans out organization-scoped realtime SSE events across local subscribers
// and optional Redis Pub/Sub replicas without polling the database per connected tab.
type EventBroker struct {
	mu     sync.RWMutex
	subs   map[string]map[chan port.Event]struct{}
	client *goredis.Client
	cancel context.CancelFunc
}

// NewEventBroker constructs a memory broker and attaches a Redis Pub/Sub bridge when configured.
func NewEventBroker(redisURL string) *EventBroker {
	b := &EventBroker{
		subs: make(map[string]map[chan port.Event]struct{}),
	}
	if redisURL == "" {
		return b
	}
	opt, err := goredis.ParseURL(redisURL)
	if err != nil {
		return b
	}
	b.client = goredis.NewClient(opt)
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	go b.listenRedis(ctx)
	return b
}

func (b *EventBroker) listenRedis(ctx context.Context) {
	ps := b.client.Subscribe(ctx, redisEventsChannel)
	defer ps.Close()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var evt port.Event
			if err := json.Unmarshal([]byte(msg.Payload), &evt); err == nil && evt.OrganizationID != "" {
				b.dispatchLocal(evt)
			}
		}
	}
}

func (b *EventBroker) dispatchLocal(evt port.Event) {
	b.mu.RLock()
	orgSubs := b.subs[evt.OrganizationID]
	targets := make([]chan port.Event, 0, len(orgSubs))
	for ch := range orgSubs {
		targets = append(targets, ch)
	}
	b.mu.RUnlock()

	for _, ch := range targets {
		select {
		case ch <- evt:
		default:
			// Slow client already has a pending refresh signal in its buffered channel.
		}
	}
}

func (b *EventBroker) Publish(ctx context.Context, evt port.Event) {
	if evt.OrganizationID == "" {
		return
	}
	if b.client != nil {
		if raw, err := json.Marshal(evt); err == nil {
			if err := b.client.Publish(ctx, redisEventsChannel, string(raw)).Err(); err == nil {
				return
			}
		}
	}
	b.dispatchLocal(evt)
}

func (b *EventBroker) Subscribe(orgID string) (<-chan port.Event, func()) {
	ch := make(chan port.Event, 8)
	b.mu.Lock()
	if b.subs[orgID] == nil {
		b.subs[orgID] = make(map[chan port.Event]struct{})
	}
	b.subs[orgID][ch] = struct{}{}
	b.mu.Unlock()

	unsubscribe := func() {
		b.mu.Lock()
		if orgSubs, ok := b.subs[orgID]; ok {
			delete(orgSubs, ch)
			if len(orgSubs) == 0 {
				delete(b.subs, orgID)
			}
		}
		b.mu.Unlock()
	}
	return ch, unsubscribe
}

func (b *EventBroker) Close() error {
	if b.cancel != nil {
		b.cancel()
	}
	if b.client != nil {
		return b.client.Close()
	}
	return nil
}
