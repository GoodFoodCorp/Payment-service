package messaging

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/payment-service/internal/adapter/outbox"
)

func TestNewAMQPPublisher(t *testing.T) {
	p := NewAMQPPublisher("amqp://guest:guest@localhost:5672/")
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", p.url)
	assert.Nil(t, p.conn)
	assert.Nil(t, p.ch)
}

func TestPublish_BrokerUnreachableIsAnErrorAndLeavesNoConnection(t *testing.T) {
	p := NewAMQPPublisher("amqp://guest:guest@127.0.0.1:1/") // nothing listens on port 1
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := p.Publish(ctx, outbox.Message{ID: "m1", RoutingKey: "payment.succeeded", Body: []byte(`{}`)})

	require.Error(t, err, "an unconfirmed message must be reported so the outbox keeps it")
	assert.Nil(t, p.conn)
	assert.Nil(t, p.ch)
}

func TestPublish_InvalidURL(t *testing.T) {
	p := NewAMQPPublisher("not-a-url")
	err := p.Publish(context.Background(), outbox.Message{ID: "m"})
	require.Error(t, err)
}

func TestClose_IsSafeWithoutConnectionAndRepeatable(t *testing.T) {
	p := NewAMQPPublisher("amqp://127.0.0.1:1/")
	p.Close()
	p.Close()
	assert.Nil(t, p.conn)
}
