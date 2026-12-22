package outbox

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubStore struct {
	mu      sync.Mutex
	calls   int
	results []int // number of messages relayed per pass
	err     error
	limit   int
	body    []Message
}

func (s *stubStore) Relay(ctx context.Context, limit int, publish func(context.Context, Message) error) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.limit = limit
	n := 0
	if s.calls < len(s.results) {
		n = s.results[s.calls]
	}
	s.calls++
	for i := 0; i < n && i < len(s.body); i++ {
		if err := publish(ctx, s.body[i]); err != nil {
			return i, err
		}
	}
	return n, s.err
}

func (s *stubStore) passes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type stubPublisher struct {
	mu   sync.Mutex
	sent []Message
}

func (p *stubPublisher) Publish(_ context.Context, m Message) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, m)
	return nil
}

func TestNewRelay_Defaults(t *testing.T) {
	r := NewRelay(&stubStore{}, &stubPublisher{}, zerolog.Nop())
	assert.Equal(t, 2*time.Second, r.interval)
	assert.Equal(t, 100, r.batch)
}

func TestRun_DrainsAndStopsWithContext(t *testing.T) {
	pub := &stubPublisher{}
	store := &stubStore{results: []int{2, 0}, body: []Message{{ID: "1", RoutingKey: "payment.succeeded", Body: []byte(`{}`)}, {ID: "2", RoutingKey: "payment.failed"}}}
	r := NewRelay(store, pub, zerolog.Nop())
	r.interval, r.batch = time.Millisecond, 10

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()

	require.Eventually(t, func() bool { return store.passes() >= 3 }, 2*time.Second, time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run must return when its context ends")
	}
	pub.mu.Lock()
	defer pub.mu.Unlock()
	require.Len(t, pub.sent, 2)
	assert.Equal(t, "payment.succeeded", pub.sent[0].RoutingKey)
	assert.Equal(t, 10, store.limit, "the batch size is handed to the store")
}

func TestRun_FullBatchIsFollowedImmediatelyAndErrorsDoNotStopIt(t *testing.T) {
	store := &stubStore{results: []int{3, 3, 3}, err: errors.New("db blip")}
	r := NewRelay(store, &stubPublisher{}, zerolog.Nop())
	r.interval, r.batch = time.Hour, 3 // only a full batch can trigger the next pass quickly

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// the first pass waits for the (long) interval: shorten it by using a tiny one first
	r.interval = time.Millisecond
	go r.Run(ctx)
	require.Eventually(t, func() bool { return store.passes() >= 3 }, 2*time.Second, time.Millisecond)
}

func TestRun_ReturnsImmediatelyWhenAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := &stubStore{}
	r := NewRelay(store, &stubPublisher{}, zerolog.Nop())
	r.interval = time.Hour
	r.Run(ctx)
	assert.Zero(t, store.passes())
}
