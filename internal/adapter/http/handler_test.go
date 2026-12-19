package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/payment-service/internal/adapter/stripe"
	"goodfood/payment-service/internal/application"
	"goodfood/payment-service/internal/domain"
)

// ── In-memory ports ─────────────────────────────────────────

type memRepo struct {
	mu       sync.Mutex
	payments map[string]*domain.Payment
	failList bool
}

func (m *memRepo) GetByOrderID(_ context.Context, id string) (*domain.Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.payments[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, domain.NewNotFoundError("payment not found")
}

func (m *memRepo) GetByIntentID(_ context.Context, id string) (*domain.Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.payments {
		if p.StripeIntentID == id {
			cp := *p
			return &cp, nil
		}
	}
	return nil, domain.NewNotFoundError("payment not found")
}

func (m *memRepo) ListByCustomer(_ context.Context, customerID string, _ domain.Page) ([]domain.Payment, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failList {
		return nil, errors.New("db down")
	}
	out := []domain.Payment{}
	for _, p := range m.payments {
		if p.CustomerID == customerID {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *memRepo) Create(_ context.Context, p *domain.Payment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := *p
	m.payments[p.OrderID] = &cp
	return nil
}

func (m *memRepo) UpdateAmount(_ context.Context, p *domain.Payment) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.payments[p.OrderID].AmountCents = p.AmountCents
	return nil
}

func (m *memRepo) Transition(_ context.Context, p *domain.Payment, from domain.PaymentStatus, _ *domain.Event) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.payments[p.OrderID].Status != from {
		return false, nil
	}
	cp := *p
	m.payments[p.OrderID] = &cp
	return true, nil
}

type memMethods struct {
	items map[string]*domain.PaymentMethod
}

func (m *memMethods) ListByCustomer(_ context.Context, customerID string) ([]domain.PaymentMethod, error) {
	out := []domain.PaymentMethod{}
	for _, x := range m.items {
		if x.CustomerID == customerID {
			out = append(out, *x)
		}
	}
	return out, nil
}

func (m *memMethods) GetByID(_ context.Context, id string) (*domain.PaymentMethod, error) {
	if x, ok := m.items[id]; ok {
		cp := *x
		return &cp, nil
	}
	return nil, domain.NewNotFoundError("payment method not found")
}

func (m *memMethods) Create(_ context.Context, x *domain.PaymentMethod) error {
	cp := *x
	m.items[x.ID] = &cp
	return nil
}

func (m *memMethods) Delete(_ context.Context, id string) error { delete(m.items, id); return nil }

func (m *memMethods) DeleteAllOf(context.Context, string) error { return nil }

type memCustomers struct{ ids map[string]string }

func (m *memCustomers) GetProviderCustomerID(_ context.Context, id string) (string, error) {
	return m.ids[id], nil
}

func (m *memCustomers) SaveProviderCustomerID(_ context.Context, id, p string) error {
	m.ids[id] = p
	return nil
}

func (m *memCustomers) ReplaceProviderCustomerID(_ context.Context, id, _, r string) error {
	m.ids[id] = r
	return nil
}

// acceptingVerifier turns the body into an event: "type intentID".
type acceptingVerifier struct{}

func (acceptingVerifier) Verify(payload []byte, _ string) (*domain.GatewayEvent, error) {
	parts := strings.Fields(string(payload))
	if len(parts) != 2 {
		return nil, errors.New("bad payload")
	}
	return &domain.GatewayEvent{ID: "evt", Type: parts[0], IntentID: parts[1]}, nil
}

type env struct {
	h    http.Handler
	repo *memRepo
}

func newEnv(t *testing.T, dbErr error) env {
	t.Helper()
	repo := &memRepo{payments: map[string]*domain.Payment{}}
	uc := application.NewUseCases(repo, stripe.NewFakeGateway(),
		&memMethods{items: map[string]*domain.PaymentMethod{}}, &memCustomers{ids: map[string]string{}})
	h := NewRouter(NewPaymentHandler(uc), NewWebhookHandler(uc, acceptingVerifier{}), RouterConfig{
		JWT:           JWTConfig{Secret: testSecret, Issuer: "goodfood-auth", Audience: "goodfood-api"},
		ServiceAPIKey: testServiceKey,
		Log:           zerolog.Nop(),
		DBCheck:       func(context.Context) error { return dbErr },
	})
	return env{h: h, repo: repo}
}

func (e env) call(t *testing.T, method, path, body string, headers map[string]string) (int, map[string]any, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec.Code, decoded, rec.Body.String()
}

func svc() map[string]string { return map[string]string{ServiceKeyHeader: testServiceKey} }

func user(t *testing.T, sub string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token(t, jwt.MapClaims{"sub": sub})}
}

const intentJSON = `{"order_id":"o1","customer_id":"cust-1","amount_cents":2598}`

// ── Health ──────────────────────────────────────────────────

func TestHealthAndReadiness(t *testing.T) {
	e := newEnv(t, nil)
	code, body, _ := e.call(t, http.MethodGet, "/healthz", "", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ok", body["status"])
	code, body, _ = e.call(t, http.MethodGet, "/readyz", "", nil)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "ready", body["status"])

	down := newEnv(t, errors.New("db down"))
	code, body, _ = down.call(t, http.MethodGet, "/readyz", "", nil)
	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Equal(t, "db unavailable", body["status"])
}

// ── Internal API ────────────────────────────────────────────

func TestInternalIntentSyncRefund(t *testing.T) {
	e := newEnv(t, nil)

	code, body, _ := e.call(t, http.MethodPost, "/internal/payments/intents", intentJSON, svc())
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "o1", body["order_id"])
	assert.Equal(t, "PENDING", body["status"])
	assert.Equal(t, float64(2598), body["amount_cents"])
	assert.NotEmpty(t, body["client_secret"])
	assert.Equal(t, "eur", body["currency"])

	// the fake provider reports success when checked
	code, body, _ = e.call(t, http.MethodGet, "/internal/payments/o1", "", svc())
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "SUCCEEDED", body["status"])
	assert.NotNil(t, body["paid_at"])
	assert.NotContains(t, body, "client_secret", "the secret is only given when creating")

	code, body, _ = e.call(t, http.MethodPost, "/internal/payments/o1/refund", "", svc())
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "REFUNDED", body["status"])
	assert.NotNil(t, body["refunded_at"])
}

func TestInternalErrors(t *testing.T) {
	e := newEnv(t, nil)

	code, body, _ := e.call(t, http.MethodPost, "/internal/payments/intents", `{not json`, svc())
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "invalid JSON body", body["error"])

	code, body, _ = e.call(t, http.MethodPost, "/internal/payments/intents", `{"order_id":"o","customer_id":"c","amount_cents":0}`, svc())
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, body["error"], "amount")

	code, _, _ = e.call(t, http.MethodGet, "/internal/payments/ghost", "", svc())
	assert.Equal(t, http.StatusNotFound, code)
	code, _, _ = e.call(t, http.MethodPost, "/internal/payments/ghost/refund", "", svc())
	assert.Equal(t, http.StatusNotFound, code)

	// another customer's order
	_, _, _ = e.call(t, http.MethodPost, "/internal/payments/intents", intentJSON, svc())
	code, _, _ = e.call(t, http.MethodPost, "/internal/payments/intents", `{"order_id":"o1","customer_id":"cust-2","amount_cents":5}`, svc())
	assert.Equal(t, http.StatusForbidden, code)

	// paid orders cannot be paid again
	_, _, _ = e.call(t, http.MethodGet, "/internal/payments/o1", "", svc())
	code, _, _ = e.call(t, http.MethodPost, "/internal/payments/intents", intentJSON, svc())
	assert.Equal(t, http.StatusConflict, code)
}

func TestRequestIDIsEchoedAndGenerated(t *testing.T) {
	e := newEnv(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("X-Request-ID", "req-42")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	assert.Equal(t, "req-42", rec.Header().Get("X-Request-ID"))

	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.NotEmpty(t, rec.Header().Get("X-Request-ID"))

	code, body, _ := e.call(t, http.MethodGet, "/internal/payments/o1", "", map[string]string{"X-Request-ID": "req-7"})
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Equal(t, "req-7", body["request_id"], "errors carry the request id")
}

// ── Public API ──────────────────────────────────────────────

func TestPublicReads(t *testing.T) {
	e := newEnv(t, nil)
	_, _, _ = e.call(t, http.MethodPost, "/internal/payments/intents", intentJSON, svc())

	code, body, _ := e.call(t, http.MethodGet, "/api/payments/o1", "", user(t, "cust-1"))
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "o1", body["order_id"])
	assert.Equal(t, "cust-1", body["customer_id"])

	code, _, _ = e.call(t, http.MethodGet, "/api/payments/o1", "", user(t, "cust-2"))
	assert.Equal(t, http.StatusForbidden, code, "nobody reads another customer's payment")

	code, _, _ = e.call(t, http.MethodGet, "/api/payments/ghost", "", user(t, "cust-1"))
	assert.Equal(t, http.StatusNotFound, code)

	code, _, raw := e.call(t, http.MethodGet, "/api/payments/me?limit=abc&offset=-1", "", user(t, "cust-1"))
	require.Equal(t, http.StatusOK, code)
	var list []map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &list))
	require.Len(t, list, 1)
	assert.Equal(t, "o1", list[0]["order_id"])

	_, _, raw = e.call(t, http.MethodGet, "/api/payments/me", "", user(t, "cust-2"))
	assert.JSONEq(t, `[]`, raw, "an empty history is an empty array, not null")

	e.repo.failList = true
	code, body, _ = e.call(t, http.MethodGet, "/api/payments/me", "", user(t, "cust-1"))
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.Equal(t, "internal server error", body["error"], "internal details are not leaked")
}

func TestAuthAcceptsCookieAndRejectsMissingOrSubjectless(t *testing.T) {
	e := newEnv(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/payments/me", nil)
	req.AddCookie(&http.Cookie{Name: "auth_token", Value: token(t, nil)})
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code)

	code, _, _ := e.call(t, http.MethodGet, "/api/payments/me", "", nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	noSub := map[string]string{"Authorization": "Bearer " + token(t, jwt.MapClaims{"sub": ""})}
	code, body, _ := e.call(t, http.MethodGet, "/api/payments/me", "", noSub)
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Equal(t, "token has no subject", body["error"])
}

func TestAuthReadsRoleSlugs(t *testing.T) {
	var got application.Actor
	h := Auth(JWTConfig{Secret: testSecret, Issuer: "goodfood-auth", Audience: "goodfood-api"})(
		http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = actorFrom(r) }))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+token(t, jwt.MapClaims{"role_slugs": []any{"Admin", "user", 7}}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, "cust-1", got.UserID)
	assert.Equal(t, []string{"admin", "user"}, got.RoleSlugs)
	assert.True(t, got.HasRole(application.RoleAdmin))
}

func TestSavedCardsFlow(t *testing.T) {
	e := newEnv(t, nil)
	auth := user(t, "cust-1")

	code, body, _ := e.call(t, http.MethodPost, "/api/payments/methods/setup-intent", "", auth)
	require.Equal(t, http.StatusCreated, code)
	assert.Contains(t, body["client_secret"], "seti_fake_")

	code, body, _ = e.call(t, http.MethodPost, "/api/payments/methods", `{"payment_method_id":"pm_card_mastercard","is_default":true}`, auth)
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, "Mastercard", body["brand"])
	assert.Equal(t, "4444", body["last4"])
	assert.Equal(t, true, body["is_default"])
	id, _ := body["id"].(string)
	require.NotEmpty(t, id)

	code, _, raw := e.call(t, http.MethodGet, "/api/payments/methods", "", auth)
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, raw, id)

	// the saved card can be used by order-service
	code, _, _ = e.call(t, http.MethodPost, "/internal/payments/intents",
		`{"order_id":"o9","customer_id":"cust-1","amount_cents":100,"payment_method_id":"`+id+`"}`, svc())
	assert.Equal(t, http.StatusCreated, code)

	code, _, _ = e.call(t, http.MethodDelete, "/api/payments/methods/"+id, "", user(t, "cust-2"))
	assert.Equal(t, http.StatusForbidden, code)
	code, _, _ = e.call(t, http.MethodDelete, "/api/payments/methods/"+id, "", auth)
	assert.Equal(t, http.StatusNoContent, code)
	code, _, _ = e.call(t, http.MethodDelete, "/api/payments/methods/"+id, "", auth)
	assert.Equal(t, http.StatusNotFound, code)
}

func TestAddMethodErrors(t *testing.T) {
	e := newEnv(t, nil)
	auth := user(t, "cust-1")
	code, _, _ := e.call(t, http.MethodPost, "/api/payments/methods", `oops`, auth)
	assert.Equal(t, http.StatusBadRequest, code)
	code, _, _ = e.call(t, http.MethodPost, "/api/payments/methods", `{}`, auth)
	assert.Equal(t, http.StatusBadRequest, code)

	big := `{"payment_method_id":"` + strings.Repeat("a", maxBodyBytes) + `"}`
	code, _, _ = e.call(t, http.MethodPost, "/api/payments/methods", big, auth)
	assert.Equal(t, http.StatusBadRequest, code, "oversized bodies are refused")
}

// ── Error mapping ───────────────────────────────────────────

func TestWriteDomainErrorMapping(t *testing.T) {
	cases := map[string]struct {
		err  error
		code int
	}{
		"validation": {domain.NewValidationError("v"), http.StatusBadRequest},
		"not found":  {domain.NewNotFoundError("n"), http.StatusNotFound},
		"forbidden":  {domain.NewForbiddenError("f"), http.StatusForbidden},
		"conflict":   {domain.NewConflictError("c"), http.StatusConflict},
		"gateway":    {domain.NewGatewayError("g"), http.StatusBadGateway},
		"unknown":    {&domain.Error{Code: "WEIRD", Message: "w"}, http.StatusInternalServerError},
		"plain":      {errors.New("secret detail"), http.StatusInternalServerError},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeDomainError(rec, httptest.NewRequest(http.MethodGet, "/", nil), c.err)
			assert.Equal(t, c.code, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.NotContains(t, rec.Body.String(), "secret detail")
		})
	}
}

// ── Webhooks ────────────────────────────────────────────────

func TestWebhookHandler(t *testing.T) {
	e := newEnv(t, nil)
	_, body, _ := e.call(t, http.MethodPost, "/internal/payments/intents", intentJSON, svc())
	intent := body["intent_id"].(string)

	code, body, _ := e.call(t, http.MethodPost, "/api/payments/webhooks/stripe", "payment_intent.payment_failed "+intent, nil)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, body["received"])
	p, _ := e.repo.GetByOrderID(context.Background(), "o1")
	assert.Equal(t, domain.StatusFailed, p.Status)

	code, _, _ = e.call(t, http.MethodPost, "/api/payments/webhooks/stripe", "payment_intent.succeeded pi_unknown", nil)
	assert.Equal(t, http.StatusOK, code, "unknown intents are acknowledged")

	code, body, _ = e.call(t, http.MethodPost, "/api/payments/webhooks/stripe", "garbage", nil)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "invalid signature", body["error"])
}

type unreadableBody struct{}

func (unreadableBody) Read([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWebhookHandler_UnreadableAndFailingProcessing(t *testing.T) {
	e := newEnv(t, nil)
	req := httptest.NewRequest(http.MethodPost, "/api/payments/webhooks/stripe", unreadableBody{})
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "unreadable body")

	// a repository failure must surface as 500 so Stripe retries
	uc := application.NewUseCases(&brokenIntentRepo{}, stripe.NewFakeGateway(), &memMethods{}, &memCustomers{})
	h := NewWebhookHandler(uc, acceptingVerifier{})
	rec = httptest.NewRecorder()
	h.Stripe(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("payment_intent.succeeded pi_1")))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "event not processed")
}

type brokenIntentRepo struct{ memRepo }

func (*brokenIntentRepo) GetByIntentID(context.Context, string) (*domain.Payment, error) {
	return nil, errors.New("db down")
}

func TestServiceKey_EmptyExpectedRefusesEverything(t *testing.T) {
	h := ServiceKey("")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(ServiceKeyHeader, "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}
