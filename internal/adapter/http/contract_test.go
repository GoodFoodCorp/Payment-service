package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/rs/zerolog"

	"goodfood/payment-service/internal/adapter/stripe"
	"goodfood/payment-service/internal/application"
	"goodfood/payment-service/internal/domain"
)

// Provider side of the order-service -> payment-service contract.
//
// testdata/order-payment.contract.json is a copy of contracts/order-payment/ at
// the root of the workspace; order-service plays the same file against its client
// (internal/adapter/paymentclient/contract_test.go). Here each request of the
// contract is replayed against the real router, handlers and use cases (the
// service's own fake payment gateway, an in-memory repository), and the response
// must keep the status, every field of the contract with its JSON type, and the
// exact value of the fields listed in "exact" (statuses, amounts: the vocabulary
// order-service branches on). Extra fields are allowed.

type providerContract struct {
	IDs          map[string]string     `json:"ids"`
	Interactions []providerInteraction `json:"interactions"`
}

type providerInteraction struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Request struct {
		Method  string            `json:"method"`
		Path    string            `json:"path"`
		Headers map[string]string `json:"headers"`
		Body    json.RawMessage   `json:"body"`
	} `json:"request"`
	Response struct {
		Status int             `json:"status"`
		Exact  []string        `json:"exact"`
		Body   json.RawMessage `json:"body"`
	} `json:"response"`
}

// contractRepo is a minimal in-memory repository: only what the internal
// endpoints touch. The embedded interface makes any other call panic loudly.
type contractRepo struct {
	domain.PaymentRepository
	mu      sync.Mutex
	byOrder map[string]*domain.Payment
}

func (r *contractRepo) GetByOrderID(_ context.Context, orderID string) (*domain.Payment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.byOrder[orderID]
	if !ok {
		return nil, domain.NewNotFoundError("payment not found for this order")
	}
	cp := *p
	return &cp, nil
}

func (r *contractRepo) Create(_ context.Context, p *domain.Payment) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *p
	r.byOrder[p.OrderID] = &cp
	return nil
}

func (r *contractRepo) Transition(_ context.Context, p *domain.Payment, from domain.PaymentStatus, _ *domain.Event) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored := r.byOrder[p.OrderID]
	if stored == nil || stored.Status != from {
		return false, nil
	}
	cp := *p
	r.byOrder[p.OrderID] = &cp
	return true, nil
}

// contractRouter sets the provider up in the given state and returns the real router.
func contractRouter(t *testing.T, c providerContract, state string) http.Handler {
	t.Helper()
	repo := &contractRepo{byOrder: map[string]*domain.Payment{}}
	seed := func(orderID, intentID string, status domain.PaymentStatus) {
		p, err := domain.NewPayment(orderID, c.IDs["customer"], intentID, 2598, "eur")
		if err != nil {
			t.Fatal(err)
		}
		p.Status = status
		repo.byOrder[orderID] = p
	}

	switch state {
	case "the order has no payment", "any":
		// nothing stored
	case "the order has a payment the provider reports as paid":
		// The fake gateway reports every intent as succeeded when checked.
		seed(c.IDs["orderAwaiting"], "pi_awaiting", domain.StatusPending)
	case "the order has a succeeded payment":
		seed(c.IDs["orderPaid"], "pi_paid", domain.StatusSucceeded)
	default:
		t.Fatalf("unknown provider state %q: add it to contractRouter", state)
	}

	uc := application.NewUseCases(repo, stripe.NewFakeGateway(), nil, nil)
	return NewRouter(NewPaymentHandler(uc), NewWebhookHandler(nil, rejectingVerifier{}), RouterConfig{
		JWT:           JWTConfig{Secret: testSecret, Issuer: "goodfood-auth", Audience: "goodfood-api"},
		ServiceAPIKey: testServiceKey,
		Log:           zerolog.Nop(),
	})
}

func loadProviderContract(t *testing.T) providerContract {
	t.Helper()
	raw, err := os.ReadFile("testdata/order-payment.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c providerContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}
	return c
}

func TestContract_OrderServiceInteractionsHold(t *testing.T) {
	c := loadProviderContract(t)

	for _, in := range c.Interactions {
		t.Run(in.Name, func(t *testing.T) {
			router := contractRouter(t, c, in.State)

			req := httptest.NewRequest(in.Request.Method, in.Request.Path, bytes.NewReader(in.Request.Body))
			req.Header.Set("Content-Type", "application/json")
			for k, v := range in.Request.Headers {
				req.Header.Set(k, strings.ReplaceAll(v, "${SERVICE_KEY}", testServiceKey))
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != in.Response.Status {
				t.Fatalf("status = %d, contract says %d; body: %s", rec.Code, in.Response.Status, rec.Body)
			}
			var want, got any
			if err := json.Unmarshal(in.Response.Body, &want); err != nil {
				t.Fatalf("contract body: %v", err)
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("response is not JSON: %q", rec.Body.String())
			}
			problems := shapeProblems("$", want, got)
			problems = append(problems, exactProblems(in.Response.Exact, want, got)...)
			if len(problems) > 0 {
				t.Errorf("response breaks the contract:\n  %s\nbody: %s", strings.Join(problems, "\n  "), rec.Body)
			}
		})
	}
}

// exactProblems checks the fields listed in "exact" (paths like "$.status"):
// same value as in the contract, not only the same type.
func exactProblems(paths []string, want, got any) []string {
	var out []string
	for _, p := range paths {
		w, wok := lookup(want, p)
		g, gok := lookup(got, p)
		switch {
		case !wok:
			out = append(out, fmt.Sprintf("%s: listed as exact but absent from the contract body", p))
		case !gok:
			out = append(out, fmt.Sprintf("%s: missing", p))
		case !reflect.DeepEqual(w, g):
			out = append(out, fmt.Sprintf("%s: expected %v, got %v", p, w, g))
		}
	}
	return out
}

func lookup(v any, path string) (any, bool) {
	for _, key := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[key]; !ok {
			return nil, false
		}
	}
	return v, true
}

// shapeProblems lists what `got` lacks compared to `want`: a missing key or a
// value of another JSON type. Arrays are compared element by element against
// the first example; extra keys are ignored.
func shapeProblems(path string, want, got any) []string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an object, got %s", path, jsonType(got))}
		}
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var out []string
		for _, k := range keys {
			gv, present := g[k]
			if !present {
				out = append(out, fmt.Sprintf("%s.%s: missing", path, k))
				continue
			}
			out = append(out, shapeProblems(path+"."+k, w[k], gv)...)
		}
		return out
	case []any:
		g, ok := got.([]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an array, got %s", path, jsonType(got))}
		}
		if len(w) == 0 {
			return nil
		}
		if len(g) == 0 {
			return []string{fmt.Sprintf("%s: empty array, the contract expects at least one element", path)}
		}
		var out []string
		for i, el := range g {
			out = append(out, shapeProblems(fmt.Sprintf("%s[%d]", path, i), w[0], el)...)
		}
		return out
	default:
		if reflect.TypeOf(want) != reflect.TypeOf(got) {
			return []string{fmt.Sprintf("%s: expected %s, got %s", path, jsonType(want), jsonType(got))}
		}
		return nil
	}
}

func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// The checkers themselves must catch a broken response, or the contract proves nothing.
func TestContract_CheckersDetectBreakingChanges(t *testing.T) {
	want := map[string]any{"status": "SUCCEEDED", "amount_cents": 2598.0}

	shape := map[string]struct {
		got     any
		problem string
	}{
		"field renamed": {map[string]any{"state": "SUCCEEDED", "amount_cents": 2598.0}, "status: missing"},
		"type changed":  {map[string]any{"status": "SUCCEEDED", "amount_cents": "25.98"}, "amount_cents: expected number"},
	}
	for name, c := range shape {
		t.Run(name, func(t *testing.T) {
			if p := strings.Join(shapeProblems("$", want, c.got), "\n"); !strings.Contains(p, c.problem) {
				t.Errorf("problems = %q, want one containing %q", p, c.problem)
			}
		})
	}

	t.Run("status vocabulary changed", func(t *testing.T) {
		got := map[string]any{"status": "succeeded", "amount_cents": 2598.0}
		if p := exactProblems([]string{"$.status"}, want, got); len(p) != 1 || !strings.Contains(p[0], "expected SUCCEEDED, got succeeded") {
			t.Errorf("problems = %v", p)
		}
	})

	t.Run("extra fields are allowed", func(t *testing.T) {
		got := map[string]any{"status": "SUCCEEDED", "amount_cents": 2598.0, "paid_at": "2026-01-01T00:00:00Z"}
		if p := append(shapeProblems("$", want, got), exactProblems([]string{"$.status", "$.amount_cents"}, want, got)...); len(p) != 0 {
			t.Errorf("problems = %v", p)
		}
	})
}
