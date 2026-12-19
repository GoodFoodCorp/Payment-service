package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestErrorConstructors(t *testing.T) {
	cases := map[ErrorCode]*Error{
		ErrCodeValidation: NewValidationError("m"),
		ErrCodeNotFound:   NewNotFoundError("m"),
		ErrCodeForbidden:  NewForbiddenError("m"),
		ErrCodeConflict:   NewConflictError("m"),
		ErrCodeGateway:    NewGatewayError("m"),
	}
	for code, err := range cases {
		assert.Equal(t, code, err.Code)
		assert.Equal(t, "m", err.Message)
		assert.Equal(t, string(code)+": m", err.Error())
	}
}

func TestNewPayment(t *testing.T) {
	p, err := NewPayment("o1", "c1", "pi_1", 1500, "")
	require.NoError(t, err)
	assert.NotEmpty(t, p.ID)
	assert.Equal(t, StatusPending, p.Status)
	assert.Equal(t, "eur", p.Currency, "currency defaults to eur")
	assert.Equal(t, int64(1500), p.AmountCents)
	assert.Equal(t, "pi_1", p.StripeIntentID)
	assert.False(t, p.CreatedAt.IsZero())

	p, err = NewPayment("o1", "c1", "pi_1", 1, "usd")
	require.NoError(t, err)
	assert.Equal(t, "usd", p.Currency)
}

func TestNewPayment_Validation(t *testing.T) {
	cases := map[string]struct {
		order, customer string
		amount          int64
	}{
		"no order":    {"", "c", 10},
		"no customer": {"o", "", 10},
		"zero amount": {"o", "c", 0},
		"negative":    {"o", "c", -5},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p, err := NewPayment(c.order, c.customer, "pi", c.amount, "eur")
			assert.Nil(t, p)
			require.Error(t, err)
			assert.Equal(t, ErrCodeValidation, err.(*Error).Code)
		})
	}
}

func TestPaymentLifecycle(t *testing.T) {
	p, _ := NewPayment("o", "c", "pi", 100, "eur")
	assert.True(t, p.IsAwaitingPayment())

	p.MarkFailed()
	assert.Equal(t, StatusFailed, p.Status)
	assert.True(t, p.IsAwaitingPayment(), "a declined payment can be retried")

	p.MarkSucceeded()
	assert.Equal(t, StatusSucceeded, p.Status)
	require.NotNil(t, p.PaidAt)
	assert.False(t, p.IsAwaitingPayment())

	p.MarkRefunded()
	assert.Equal(t, StatusRefunded, p.Status)
	require.NotNil(t, p.RefundedAt)
	assert.False(t, p.IsAwaitingPayment())

	q, _ := NewPayment("o2", "c", "pi2", 100, "eur")
	q.MarkCanceled()
	assert.Equal(t, StatusCanceled, q.Status)
	assert.False(t, q.IsAwaitingPayment())
}

func TestPaymentIsOwnedBy(t *testing.T) {
	p, _ := NewPayment("o", "c1", "pi", 100, "eur")
	assert.True(t, p.IsOwnedBy("c1"))
	assert.False(t, p.IsOwnedBy("c2"))
}

func TestStatusFromProvider(t *testing.T) {
	assert.Equal(t, StatusSucceeded, StatusFromProvider("succeeded"))
	assert.Equal(t, StatusCanceled, StatusFromProvider("canceled"))
	for _, s := range []string{"requires_payment_method", "requires_action", "processing", ""} {
		assert.Equal(t, StatusPending, StatusFromProvider(s), s)
	}
}

func TestNewPaymentEvent(t *testing.T) {
	p, _ := NewPayment("o", "c", "pi", 250, "eur")
	p.MarkSucceeded()
	ev := NewPaymentEvent(EventPaymentSucceeded, p)
	assert.NotEmpty(t, ev.ID)
	assert.Equal(t, "payment.succeeded", ev.Type)
	assert.False(t, ev.OccurredAt.IsZero())
	assert.Equal(t, PaymentEventData{PaymentID: p.ID, OrderID: "o", CustomerID: "c", AmountCents: 250, Currency: "eur", Status: "SUCCEEDED"}, ev.Data)
	assert.NotEqual(t, ev.ID, NewPaymentEvent(EventPaymentSucceeded, p).ID)
}

func TestNewPaymentMethod(t *testing.T) {
	card := &CardDetails{ProviderID: "pm_1", HolderName: "  Marie  ", Brand: "Visa", Last4: "4242", ExpMonth: 12, ExpYear: time.Now().Year() + 2}
	m, err := NewPaymentMethod("c1", card, true)
	require.NoError(t, err)
	assert.Equal(t, "Marie", m.CardholderName, "name is trimmed")
	assert.Equal(t, "pm_1", m.ProviderPaymentMethodID)
	assert.Equal(t, "4242", m.Last4)
	assert.True(t, m.IsDefault)
	assert.True(t, m.IsOwnedBy("c1"))
	assert.False(t, m.IsOwnedBy("c2"))
}

func TestNewPaymentMethod_Validation(t *testing.T) {
	now := time.Now().UTC()
	valid := CardDetails{ProviderID: "pm", ExpMonth: 1, ExpYear: now.Year() + 1}
	expiredYear := valid
	expiredYear.ExpYear = now.Year() - 1
	expiredMonth := valid
	expiredMonth.ExpYear, expiredMonth.ExpMonth = now.Year(), int(now.Month())-1
	noID := valid
	noID.ProviderID = ""

	cases := map[string]struct {
		customer string
		card     *CardDetails
	}{
		"no customer":    {"", &valid},
		"nil card":       {"c", nil},
		"no provider id": {"c", &noID},
		"expired year":   {"c", &expiredYear},
		"expired month":  {"c", &expiredMonth},
	}
	for name, c := range cases {
		if name == "expired month" && now.Month() == time.January {
			continue // no earlier month in the current year
		}
		t.Run(name, func(t *testing.T) {
			m, err := NewPaymentMethod(c.customer, c.card, false)
			assert.Nil(t, m)
			require.Error(t, err)
			assert.Equal(t, ErrCodeValidation, err.(*Error).Code)
		})
	}
}
