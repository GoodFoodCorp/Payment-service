package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/payment-service/internal/domain"
)

type recorded struct {
	method, path, idem, user string
	form                     url.Values
}

// stripeServer answers every call with the given status and body and records
// the last request it saw.
func stripeServer(t *testing.T, status int, body string) (*Client, *recorded) {
	t.Helper()
	rec := &recorded{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rec.method, rec.path, rec.form = r.Method, r.URL.EscapedPath(), r.PostForm
		rec.idem = r.Header.Get("Idempotency-Key")
		rec.user, _, _ = r.BasicAuth()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := NewClient("sk_test_dummy")
	c.baseURL = srv.URL
	return c, rec
}

const intentBody = `{"id":"pi_1","client_secret":"pi_1_secret","status":"requires_payment_method","amount":2598,"currency":"eur"}`

func TestNewClient(t *testing.T) {
	c := NewClient("sk_test_dummy")
	assert.Equal(t, apiBase, c.baseURL)
	assert.NotZero(t, c.http.Timeout)
}

func TestCreateIntent_SendsFormAndIdempotencyKey(t *testing.T) {
	c, rec := stripeServer(t, 200, intentBody)

	intent, err := c.CreateIntent(context.Background(), domain.IntentRequest{
		OrderID: "o1", AmountCents: 2598, Currency: "eur",
		ProviderCustomerID: "cus_1", ProviderPaymentMethodID: "pm_1",
	}, "intent-o1-2598")

	require.NoError(t, err)
	assert.Equal(t, &domain.PaymentIntent{ID: "pi_1", ClientSecret: "pi_1_secret", Status: "requires_payment_method", AmountCents: 2598, Currency: "eur"}, intent)
	assert.Equal(t, http.MethodPost, rec.method)
	assert.Equal(t, "/payment_intents", rec.path)
	assert.Equal(t, "intent-o1-2598", rec.idem)
	assert.Equal(t, "sk_test_dummy", rec.user)
	assert.Equal(t, "2598", rec.form.Get("amount"))
	assert.Equal(t, "o1", rec.form.Get("metadata[order_id]"))
	assert.Equal(t, "cus_1", rec.form.Get("customer"))
	assert.Equal(t, "pm_1", rec.form.Get("payment_method"))
}

func TestCreateIntent_OmitsSavedCardFieldsWhenAbsent(t *testing.T) {
	c, rec := stripeServer(t, 200, intentBody)
	_, err := c.CreateIntent(context.Background(), domain.IntentRequest{OrderID: "o1", AmountCents: 1, Currency: "eur"}, "k")
	require.NoError(t, err)
	assert.False(t, rec.form.Has("customer"))
	assert.False(t, rec.form.Has("payment_method"))
}

func TestGetIntent_EscapesTheID(t *testing.T) {
	c, rec := stripeServer(t, 200, intentBody)
	intent, err := c.GetIntent(context.Background(), "pi/../x")
	require.NoError(t, err)
	assert.Equal(t, "pi_1", intent.ID)
	assert.Equal(t, http.MethodGet, rec.method)
	assert.Equal(t, "/payment_intents/pi%2F..%2Fx", rec.path)
}

func TestUpdateCancelRefund(t *testing.T) {
	c, rec := stripeServer(t, 200, intentBody)

	_, err := c.UpdateIntentAmount(context.Background(), "pi_1", 999)
	require.NoError(t, err)
	assert.Equal(t, "/payment_intents/pi_1", rec.path)
	assert.Equal(t, "999", rec.form.Get("amount"))

	require.NoError(t, c.CancelIntent(context.Background(), "pi_1"))
	assert.Equal(t, "/payment_intents/pi_1/cancel", rec.path)

	require.NoError(t, c.Refund(context.Background(), "pi_1", "refund-o1"))
	assert.Equal(t, "/refunds", rec.path)
	assert.Equal(t, "pi_1", rec.form.Get("payment_intent"))
	assert.Equal(t, "refund-o1", rec.idem)
}

func TestCustomerCalls(t *testing.T) {
	c, rec := stripeServer(t, 200, `{"id":"cus_9","client_secret":"seti_secret"}`)

	id, err := c.CreateCustomer(context.Background(), "u1")
	require.NoError(t, err)
	assert.Equal(t, "cus_9", id)
	assert.Equal(t, "customer-u1", rec.idem)
	assert.Equal(t, "u1", rec.form.Get("metadata[customer_id]"))

	secret, err := c.CreateSetupIntent(context.Background(), "cus_9")
	require.NoError(t, err)
	assert.Equal(t, "seti_secret", secret)
	assert.Equal(t, "/setup_intents", rec.path)
	assert.Equal(t, "cus_9", rec.form.Get("customer"))

	require.NoError(t, c.DetachCard(context.Background(), "pm_1"))
	assert.Equal(t, "/payment_methods/pm_1/detach", rec.path)
}

func TestHasCustomer(t *testing.T) {
	c, _ := stripeServer(t, 200, `{"id":"cus_1"}`)
	ok, err := c.HasCustomer(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.True(t, ok)

	c, _ = stripeServer(t, 200, `{"id":"cus_1","deleted":true}`)
	ok, err = c.HasCustomer(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.False(t, ok, "a deleted customer is unknown")

	c, _ = stripeServer(t, 404, `{"error":{"code":"resource_missing","message":"No such customer"}}`)
	ok, err = c.HasCustomer(context.Background(), "cus_1")
	require.NoError(t, err)
	assert.False(t, ok)

	c, _ = stripeServer(t, 400, `{"error":{"code":"resource_missing"}}`)
	ok, err = c.HasCustomer(context.Background(), "cus_1")
	require.NoError(t, err, "resource_missing means unknown, whatever the status")
	assert.False(t, ok)

	c, _ = stripeServer(t, 500, `{}`)
	_, err = c.HasCustomer(context.Background(), "cus_1")
	require.Error(t, err)
}

func TestGetCustomerCard(t *testing.T) {
	c, rec := stripeServer(t, 200, `{"id":"pm_1","billing_details":{"name":"Marie"},"card":{"brand":"visa","last4":"4242","exp_month":12,"exp_year":2034}}`)
	card, err := c.GetCustomerCard(context.Background(), "cus_1", "pm_1")
	require.NoError(t, err)
	assert.Equal(t, &domain.CardDetails{ProviderID: "pm_1", HolderName: "Marie", Brand: "Visa", Last4: "4242", ExpMonth: 12, ExpYear: 2034}, card)
	assert.Equal(t, "/customers/cus_1/payment_methods/pm_1", rec.path)
}

func TestGetCustomerCard_NotACard(t *testing.T) {
	c, _ := stripeServer(t, 200, `{"id":"pm_sepa"}`)
	card, err := c.GetCustomerCard(context.Background(), "cus_1", "pm_sepa")
	assert.Nil(t, card)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a card")
}

func TestErrorStatusIsAlwaysAnError(t *testing.T) {
	c, _ := stripeServer(t, 402, `{"error":{"code":"card_declined","message":"Your card was declined"}}`)
	_, err := c.GetIntent(context.Background(), "pi_1")
	var failure *statusError
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, 402, failure.Status)
	assert.Equal(t, "card_declined", failure.Code)
	assert.Equal(t, "stripe 402: Your card was declined", err.Error())

	c, _ = stripeServer(t, 502, `<html>bad gateway</html>`)
	err = c.CancelIntent(context.Background(), "pi_1")
	require.ErrorAs(t, err, &failure)
	assert.Equal(t, "stripe returned 502", err.Error())
}

func TestInvalidJSONAnswerIsAnError(t *testing.T) {
	c, _ := stripeServer(t, 200, `not json`)
	_, err := c.GetIntent(context.Background(), "pi_1")
	require.Error(t, err)
}

func TestUnreachableAndBadRequest(t *testing.T) {
	c := NewClient("sk_test_dummy")
	c.baseURL = "http://127.0.0.1:1" // nothing listens here
	_, err := c.GetIntent(context.Background(), "pi_1")
	require.Error(t, err)

	c.baseURL = "http://bad host" // invalid URL: the request cannot be built
	_, err = c.GetIntent(context.Background(), "pi_1")
	require.Error(t, err)
}

func TestDisplayBrand(t *testing.T) {
	cases := map[string]string{
		"visa": "Visa", "mastercard": "Mastercard", "amex": "American Express",
		"": "Carte", "discover": "Discover",
	}
	for in, want := range cases {
		assert.Equal(t, want, displayBrand(in), in)
	}
}
