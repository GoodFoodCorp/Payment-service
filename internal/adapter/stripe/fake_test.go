package stripe

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/payment-service/internal/domain"
)

func TestFakeGateway_IntentLifecycle(t *testing.T) {
	ctx := context.Background()
	f := NewFakeGateway()

	intent, err := f.CreateIntent(ctx, domain.IntentRequest{AmountCents: 1200, Currency: "eur"}, "k")
	require.NoError(t, err)
	assert.Contains(t, intent.ID, "pi_fake_")
	assert.Equal(t, intent.ID+"_secret_fake", intent.ClientSecret)
	assert.Equal(t, int64(1200), intent.AmountCents)
	assert.Equal(t, "requires_payment_method", intent.Status)

	got, err := f.GetIntent(ctx, intent.ID)
	require.NoError(t, err)
	assert.Equal(t, "succeeded", got.Status, "the demo checkout completes without a card")

	updated, err := f.UpdateIntentAmount(ctx, intent.ID, 800)
	require.NoError(t, err)
	assert.Equal(t, int64(800), updated.AmountCents)

	require.NoError(t, f.CancelIntent(ctx, intent.ID))
	require.NoError(t, f.Refund(ctx, intent.ID, "k"))
	require.NoError(t, f.DetachCard(ctx, "pm_card_visa"))
}

func TestFakeGateway_Customers(t *testing.T) {
	ctx := context.Background()
	f := NewFakeGateway()

	id, err := f.CreateCustomer(ctx, "u1")
	require.NoError(t, err)
	assert.Equal(t, "cus_fake_u1", id)

	known, _ := f.HasCustomer(ctx, id)
	assert.True(t, known)
	known, _ = f.HasCustomer(ctx, "cus_real_123")
	assert.False(t, known, "a mapping from another provider account is unknown")

	secret, err := f.CreateSetupIntent(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "seti_fake_cus_fake_u1_secret_fake", secret)
}

func TestFakeGateway_Cards(t *testing.T) {
	f := NewFakeGateway()
	cases := map[string][2]string{
		"pm_card_visa":       {"Visa", "4242"},
		"pm_card_mastercard": {"Mastercard", "4444"},
		"pm_card_amex":       {"American Express", "8431"},
	}
	for pm, want := range cases {
		card, err := f.GetCustomerCard(context.Background(), "cus", pm)
		require.NoError(t, err)
		assert.Equal(t, pm, card.ProviderID)
		assert.Equal(t, want[0], card.Brand)
		assert.Equal(t, want[1], card.Last4)
	}
}
