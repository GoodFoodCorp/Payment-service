package postgres

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"goodfood/payment-service/internal/domain"
)

// Producer side of the payment-service -> order-service event contract.
//
// testdata/payment-events.contract.json is a copy of contracts/payment-events/
// at the root of the workspace; order-service parses the same messages
// (internal/adapter/messaging/contract_test.go). Here the event is built by the
// domain and serialised by the outbox code that feeds the broker, then compared to
// the contract: every field with its JSON type, the exact value of the fields
// listed in "exact", and the routing key equal to the event type. Extra fields are allowed.

type eventContract struct {
	Messages []struct {
		Name       string          `json:"name"`
		RoutingKey string          `json:"routingKey"`
		Exact      []string        `json:"exact"`
		Body       json.RawMessage `json:"body"`
	} `json:"messages"`
}

func loadEventContract(t *testing.T, file string) eventContract {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var c eventContract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatalf("contract is not valid JSON: %v", err)
	}
	return c
}

// shapeProblems lists what `got` lacks compared to `want`: a missing key or a
// value of another JSON type. Extra keys are ignored.
func shapeProblems(path string, want, got any) []string {
	if w, ok := want.(map[string]any); ok {
		g, ok := got.(map[string]any)
		if !ok {
			return []string{fmt.Sprintf("%s: expected an object, got %T", path, got)}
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
	}
	if reflect.TypeOf(want) != reflect.TypeOf(got) {
		return []string{fmt.Sprintf("%s: expected %T, got %T", path, want, got)}
	}
	return nil
}

// exactProblems checks the "$.a.b" paths listed in "exact": same value as in the contract.
func exactProblems(paths []string, want, got any) []string {
	var out []string
	pick := func(v any, path string) (any, bool) {
		for _, k := range strings.Split(strings.TrimPrefix(path, "$."), ".") {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, false
			}
			if v, ok = m[k]; !ok {
				return nil, false
			}
		}
		return v, true
	}
	for _, p := range paths {
		w, _ := pick(want, p)
		g, ok := pick(got, p)
		switch {
		case !ok:
			out = append(out, p+": missing")
		case !reflect.DeepEqual(w, g):
			out = append(out, fmt.Sprintf("%s: expected %v, got %v", p, w, g))
		}
	}
	return out
}

func paymentFixture() *domain.Payment {
	return &domain.Payment{
		ID: "pppppppp-pppp-pppp-pppp-pppppppppppp", OrderID: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		CustomerID: "cccccccc-cccc-cccc-cccc-cccccccccccc", AmountCents: 2598, Currency: "eur",
		Status: domain.StatusSucceeded,
	}
}

func TestEventContract_PublishedMessagesHold(t *testing.T) {
	c := loadEventContract(t, "testdata/payment-events.contract.json")
	built := map[string]*domain.Event{"payment succeeded": domain.NewPaymentEvent(domain.EventPaymentSucceeded, paymentFixture())}

	for _, m := range c.Messages {
		t.Run(m.Name, func(t *testing.T) {
			ev := built[m.Name]
			if ev == nil {
				t.Fatalf("no fixture for %q: add it to this test", m.Name)
			}
			body, err := marshalEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			_ = json.Unmarshal(m.Body, &want)
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			problems := append(shapeProblems("$", want, got), exactProblems(m.Exact, want, got)...)
			if ev.Type != m.RoutingKey {
				problems = append(problems, fmt.Sprintf("routing key %q, contract says %q", ev.Type, m.RoutingKey))
			}
			if len(problems) > 0 {
				t.Errorf("message breaks the contract:\n  %s\nbody: %s", strings.Join(problems, "\n  "), body)
			}
		})
	}
	if len(built) != len(c.Messages) {
		t.Errorf("%d fixtures for %d messages of the contract", len(built), len(c.Messages))
	}
}
