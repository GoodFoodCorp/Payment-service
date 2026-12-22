package http

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"goodfood/payment-service/internal/adapter/stripe"
	"goodfood/payment-service/internal/application"
	"goodfood/payment-service/internal/domain"
)

// Contract of the Stripe webhook endpoint.
//
// Stripe is the caller and is not ours to test: testdata/stripe-webhooks.contract.json
// (a copy of contracts/stripe-webhooks/) holds event payloads in the shape Stripe
// sends them (with the many fields we do not read), the signature state of the call,
// and what payment-service must do. Each is replayed against the real router, the
// real signature verifier and the real use cases (in-memory repository), with the
// Stripe-Signature header computed here from Stripe's documented scheme
// (HMAC-SHA256 of "timestamp.payload"), independently of the code under test.

type webhookContract struct {
	Secret       string            `json:"secret"`
	Path         string            `json:"path"`
	IDs          map[string]string `json:"ids"`
	Interactions []struct {
		Name      string          `json:"name"`
		State     string          `json:"state"`
		Event     json.RawMessage `json:"event"`
		Signature string          `json:"signature"`
		Expect    struct {
			Status    int             `json:"status"`
			Body      json.RawMessage `json:"body"`
			Payment   *string         `json:"payment"`
			Published []string        `json:"published"`
		} `json:"expect"`
	} `json:"interactions"`
}

// webhookRepo stores payments by order and keeps the events written with a transition.
type webhookRepo struct {
	domain.PaymentRepository
	mu       sync.Mutex
	payments map[string]*domain.Payment
	events   []string
}

func (r *webhookRepo) GetByIntentID(_ context.Context, intentID string) (*domain.Payment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.payments {
		if p.StripeIntentID == intentID {
			cp := *p
			return &cp, nil
		}
	}
	return nil, domain.NewNotFoundError("payment not found")
}

func (r *webhookRepo) GetByOrderID(_ context.Context, orderID string) (*domain.Payment, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.payments[orderID]
	if !ok {
		return nil, domain.NewNotFoundError("payment not found")
	}
	cp := *p
	return &cp, nil
}

func (r *webhookRepo) Transition(_ context.Context, p *domain.Payment, from domain.PaymentStatus, e *domain.Event) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stored := r.payments[p.OrderID]
	if stored == nil || stored.Status != from {
		return false, nil
	}
	cp := *p
	r.payments[p.OrderID] = &cp
	if e != nil {
		r.events = append(r.events, e.Type)
	}
	return true, nil
}

func TestContract_StripeWebhooksHold(t *testing.T) {
	raw, err := os.ReadFile("testdata/stripe-webhooks.contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c webhookContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	var ids struct {
		IDs map[string]string `json:"ids"`
	}
	_ = json.Unmarshal(raw, &ids)

	for _, in := range c.Interactions {
		t.Run(in.Name, func(t *testing.T) {
			repo := &webhookRepo{payments: map[string]*domain.Payment{}}
			seed := func(status domain.PaymentStatus) {
				p, err := domain.NewPayment(ids.IDs["order"], "cccccccc-cccc-cccc-cccc-cccccccccccc", ids.IDs["intent"], 2598, "eur")
				if err != nil {
					t.Fatal(err)
				}
				p.Status = status
				repo.payments[p.OrderID] = p
			}
			switch in.State {
			case "the payment awaits the customer":
				seed(domain.StatusPending)
			case "the payment succeeded":
				seed(domain.StatusSucceeded)
			case "no payment has this intent":
				// another platform's intent: nothing stored for pi_other
			default:
				t.Fatalf("unknown provider state %q: add it to this test", in.State)
			}

			uc := application.NewUseCases(repo, nil, nil, nil)
			router := NewRouter(NewPaymentHandler(uc), NewWebhookHandler(uc, stripe.NewWebhookVerifier(c.Secret)), RouterConfig{
				JWT: JWTConfig{Secret: testSecret, Issuer: "goodfood-auth", Audience: "goodfood-api"}, ServiceAPIKey: testServiceKey, Log: zerolog.Nop(),
			})

			payload := []byte(in.Event)
			req := httptest.NewRequest(http.MethodPost, c.Path, bytes.NewReader(payload))
			switch in.Signature {
			case "valid":
				req.Header.Set("Stripe-Signature", stripeSignature(c.Secret, time.Now(), payload))
			case "stale":
				req.Header.Set("Stripe-Signature", stripeSignature(c.Secret, time.Now().Add(-time.Hour), payload))
			case "invalid":
				req.Header.Set("Stripe-Signature", stripeSignature("whsec_someone_else", time.Now(), payload))
			case "missing":
			default:
				t.Fatalf("unknown signature mode %q", in.Signature)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != in.Expect.Status {
				t.Fatalf("status = %d, contract says %d; body: %s", rec.Code, in.Expect.Status, rec.Body)
			}
			var want, got map[string]any
			_ = json.Unmarshal(in.Expect.Body, &want)
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			for k, v := range want {
				if !reflect.DeepEqual(got[k], v) {
					t.Errorf("body.%s = %v, contract says %v", k, got[k], v)
				}
			}

			stored := repo.payments[ids.IDs["order"]]
			switch {
			case in.Expect.Payment == nil && stored != nil:
				t.Errorf("a payment exists, the contract expects none")
			case in.Expect.Payment != nil && stored == nil:
				t.Errorf("no payment, the contract expects %s", *in.Expect.Payment)
			case in.Expect.Payment != nil && string(stored.Status) != *in.Expect.Payment:
				t.Errorf("payment is %s, contract says %s", stored.Status, *in.Expect.Payment)
			}
			if !reflect.DeepEqual(append([]string{}, repo.events...), append([]string{}, in.Expect.Published...)) {
				t.Errorf("published events = %v, contract says %v", repo.events, in.Expect.Published)
			}
		})
	}
}

// stripeSignature builds the header the way Stripe documents it.
func stripeSignature(secret string, at time.Time, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = fmt.Fprintf(mac, "%s.%s", strconv.FormatInt(at.Unix(), 10), payload)
	return fmt.Sprintf("t=%d,v1=%s", at.Unix(), hex.EncodeToString(mac.Sum(nil)))
}
