package application

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"goodfood/payment-service/internal/domain"
)

var errBoom = errors.New("boom")

// failingRepo lets a test break one repository operation at a time.
type failingRepo struct {
	*fakeRepo
	failGet, failCreate, failUpdate, failTransition, failList bool
	conflictOnCreate                                          bool
	transitionApplied                                         *bool
}

func (r *failingRepo) GetByOrderID(c context.Context, id string) (*domain.Payment, error) {
	if r.failGet {
		return nil, errBoom
	}
	return r.fakeRepo.GetByOrderID(c, id)
}

func (r *failingRepo) GetByIntentID(c context.Context, id string) (*domain.Payment, error) {
	if r.failGet {
		return nil, errBoom
	}
	return r.fakeRepo.GetByIntentID(c, id)
}

func (r *failingRepo) ListByCustomer(c context.Context, id string, p domain.Page) ([]domain.Payment, error) {
	if r.failList {
		return nil, errBoom
	}
	return r.fakeRepo.ListByCustomer(c, id, p)
}

func (r *failingRepo) Create(c context.Context, p *domain.Payment) error {
	if r.failCreate {
		return errBoom
	}
	if r.conflictOnCreate {
		// A concurrent call stored the payment first.
		_ = r.fakeRepo.Create(c, p)
		return domain.NewConflictError("exists")
	}
	return r.fakeRepo.Create(c, p)
}

func (r *failingRepo) UpdateAmount(c context.Context, p *domain.Payment) error {
	if r.failUpdate {
		return errBoom
	}
	return r.fakeRepo.UpdateAmount(c, p)
}

func (r *failingRepo) Transition(c context.Context, p *domain.Payment, from domain.PaymentStatus, e *domain.Event) (bool, error) {
	if r.failTransition {
		return false, errBoom
	}
	if r.transitionApplied != nil && !*r.transitionApplied {
		return false, nil
	}
	return r.fakeRepo.Transition(c, p, from, e)
}

func withRepo(r *failingRepo) fixture {
	f := setup()
	r.fakeRepo = f.repo
	f.uc = NewUseCases(r, f.gw, f.methods, f.customers)
	return f
}

func TestActorHasRole(t *testing.T) {
	a := Actor{UserID: "u", RoleSlugs: []string{"user", RoleAdmin}}
	assert.True(t, a.HasRole(RoleAdmin))
	assert.False(t, Actor{UserID: "u"}.HasRole(RoleAdmin))
	assert.False(t, Actor{RoleSlugs: []string{"user"}}.HasRole(RoleAdmin))
}

func TestNormalizePage_Bounds(t *testing.T) {
	assert.Equal(t, domain.Page{Limit: DefaultPageSize, Offset: 0}, NormalizePage(0, -3))
	assert.Equal(t, domain.Page{Limit: MaxPageSize, Offset: 10}, NormalizePage(10_000, 10))
	assert.Equal(t, domain.Page{Limit: 7, Offset: 2}, NormalizePage(7, 2))
}

func TestCreateIntent_RepositoryAndProviderFailures(t *testing.T) {
	t.Run("lookup failure is returned as is", func(t *testing.T) {
		f := withRepo(&failingRepo{failGet: true})
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		assert.ErrorIs(t, err, errBoom)
		assert.Zero(t, f.gw.createCalls)
	})
	t.Run("provider failure becomes a gateway error", func(t *testing.T) {
		f := setup()
		f.gw.failOperations = true
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("create failure", func(t *testing.T) {
		f := withRepo(&failingRepo{failCreate: true})
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("concurrent creation resumes the stored payment", func(t *testing.T) {
		f := withRepo(&failingRepo{conflictOnCreate: true})
		out, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		require.NoError(t, err)
		assert.Equal(t, "o", out.Payment.OrderID)
		assert.Equal(t, domain.StatusPending, out.Payment.Status)
	})
	t.Run("a payment the provider already succeeded is recorded as paid", func(t *testing.T) {
		f := setup()
		f.gw.status = "succeeded"
		_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		out, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		// the first call stored a pending payment; GetIntent now says succeeded
		require.NoError(t, err)
		assert.Equal(t, domain.StatusSucceeded, out.Payment.Status)
		assert.Equal(t, []string{domain.EventPaymentSucceeded}, f.repo.eventTypes())
	})
}

func TestResumeIntent_Failures(t *testing.T) {
	prepare := func(r *failingRepo) fixture {
		f := withRepo(r)
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		require.NoError(t, err)
		return f
	}
	t.Run("provider read failure", func(t *testing.T) {
		f := prepare(&failingRepo{})
		f.gw.failOperations = true
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("amount update failure at the provider", func(t *testing.T) {
		f := prepare(&failingRepo{})
		f.gw.failOperations = true
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 200))
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("amount update failure in the repository", func(t *testing.T) {
		f := prepare(&failingRepo{failUpdate: true})
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 200))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("transition failure", func(t *testing.T) {
		f := prepare(&failingRepo{failTransition: true})
		f.gw.status = "succeeded"
		_, err := f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		assert.ErrorIs(t, err, errBoom)
	})
}

func TestCreateIntent_SavedCardFailures(t *testing.T) {
	f := setup()
	in := intentFor("o", 100)

	in.PaymentMethodID = "missing"
	_, err := f.uc.CreateIntentForOrder(ctx, in)
	requireCode(t, err, domain.ErrCodeNotFound)

	f.methods.items["legacy"] = &domain.PaymentMethod{ID: "legacy", CustomerID: customer.UserID}
	in.PaymentMethodID = "legacy"
	_, err = f.uc.CreateIntentForOrder(ctx, in)
	requireCode(t, err, domain.ErrCodeValidation)
	assert.Zero(t, f.gw.createCalls)
}

func TestSyncPayment_Paths(t *testing.T) {
	f := setup()
	_, err := f.uc.SyncPayment(ctx, "ghost")
	requireCode(t, err, domain.ErrCodeNotFound)

	_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
	f.gw.failOperations = true
	_, err = f.uc.SyncPayment(ctx, "o")
	requireCode(t, err, domain.ErrCodeGateway)

	f.gw.failOperations = false
	f.gw.status = "canceled"
	p, err := f.uc.SyncPayment(ctx, "o")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusCanceled, p.Status)
	assert.Empty(t, f.repo.eventTypes(), "a cancellation publishes no event")

	// A closed payment is returned without asking the provider again.
	f.gw.failOperations = true
	p, err = f.uc.SyncPayment(ctx, "o")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusCanceled, p.Status)
}

func TestSyncPayment_LostRaceReturnsStoredTruth(t *testing.T) {
	applied := false
	r := &failingRepo{transitionApplied: &applied}
	f := withRepo(r)
	_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
	f.gw.status = "succeeded"

	p, err := f.uc.SyncPayment(ctx, "o")

	require.NoError(t, err)
	assert.Equal(t, domain.StatusPending, p.Status, "the stored payment wins over the lost write")
	assert.Empty(t, f.repo.eventTypes())
}

func TestRefundOrder_ProviderFailureOnCancel(t *testing.T) {
	f := setup()
	_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
	f.gw.failOperations = true
	_, err := f.uc.RefundOrder(ctx, "o")
	requireCode(t, err, domain.ErrCodeGateway)
}

func TestRefundOrder_AlreadyClosedIsLeftAlone(t *testing.T) {
	f := setup()
	_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
	f.gw.status = "succeeded"
	_, _ = f.uc.RefundOrder(ctx, "o")
	require.Len(t, f.gw.refunds, 1)

	p, err := f.uc.RefundOrder(ctx, "o")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusRefunded, p.Status)
	assert.Len(t, f.gw.refunds, 1, "no second refund")
}

func TestRefundOrder_TransitionFailure(t *testing.T) {
	f := withRepo(&failingRepo{})
	_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
	f.gw.status = "succeeded"
	_, _ = f.uc.SyncPayment(ctx, "o")
	r := &failingRepo{failTransition: true, fakeRepo: f.repo}
	f.uc = NewUseCases(r, f.gw, f.methods, f.customers)
	_, err := f.uc.RefundOrder(ctx, "o")
	assert.ErrorIs(t, err, errBoom)
}

func TestHandleProviderEvent_Transitions(t *testing.T) {
	newPaid := func() fixture {
		f := setup()
		_, _ = f.uc.CreateIntentForOrder(ctx, intentFor("o", 100))
		return f
	}
	ev := func(typ string) domain.GatewayEvent { return domain.GatewayEvent{ID: "e", Type: typ, IntentID: "pi_o"} }

	t.Run("failure keeps the payment retryable and publishes", func(t *testing.T) {
		f := newPaid()
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentFailed)))
		p, _ := f.repo.GetByOrderID(ctx, "o")
		assert.Equal(t, domain.StatusFailed, p.Status)
		assert.Equal(t, []string{domain.EventPaymentFailed}, f.repo.eventTypes())
		// replay is ignored: only a pending payment can fail
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentFailed)))
		assert.Len(t, f.repo.eventTypes(), 1)
	})
	t.Run("cancellation", func(t *testing.T) {
		f := newPaid()
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentCanceled)))
		p, _ := f.repo.GetByOrderID(ctx, "o")
		assert.Equal(t, domain.StatusCanceled, p.Status)
	})
	t.Run("refund of an unpaid payment is ignored", func(t *testing.T) {
		f := newPaid()
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayChargeRefunded)))
		p, _ := f.repo.GetByOrderID(ctx, "o")
		assert.Equal(t, domain.StatusPending, p.Status)
	})
	t.Run("refund of a paid payment", func(t *testing.T) {
		f := newPaid()
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentSucceeded)))
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayChargeRefunded)))
		p, _ := f.repo.GetByOrderID(ctx, "o")
		assert.Equal(t, domain.StatusRefunded, p.Status)
		assert.Equal(t, []string{domain.EventPaymentSucceeded, domain.EventPaymentRefunded}, f.repo.eventTypes())
	})
	t.Run("unknown event type and empty intent are ignored", func(t *testing.T) {
		f := newPaid()
		require.NoError(t, f.uc.HandleProviderEvent(ctx, ev("customer.created")))
		require.NoError(t, f.uc.HandleProviderEvent(ctx, domain.GatewayEvent{Type: domain.GatewayIntentSucceeded}))
		p, _ := f.repo.GetByOrderID(ctx, "o")
		assert.Equal(t, domain.StatusPending, p.Status)
	})
	t.Run("repository failure is returned so the provider retries", func(t *testing.T) {
		f := withRepo(&failingRepo{failGet: true})
		assert.ErrorIs(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentSucceeded)), errBoom)
	})
	t.Run("transition failure is returned", func(t *testing.T) {
		f := newPaid()
		f.uc = NewUseCases(&failingRepo{fakeRepo: f.repo, failTransition: true}, f.gw, f.methods, f.customers)
		assert.ErrorIs(t, f.uc.HandleProviderEvent(ctx, ev(domain.GatewayIntentFailed)), errBoom)
	})
}

func TestQueries_Failures(t *testing.T) {
	f := withRepo(&failingRepo{failGet: true, failList: true})
	_, err := f.uc.GetPayment(ctx, customer, "o")
	assert.ErrorIs(t, err, errBoom)
	_, err = f.uc.ListMyPayments(ctx, customer, domain.Page{Limit: 10})
	assert.ErrorIs(t, err, errBoom)
}

func TestPaymentMethods_Failures(t *testing.T) {
	t.Run("setup intent: provider failure", func(t *testing.T) {
		f := setup()
		f.gw.failOperations = true
		_, err := f.uc.CreateCardSetup(ctx, customer)
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("add: empty id", func(t *testing.T) {
		_, err := setup().uc.AddPaymentMethod(ctx, customer, domain.PaymentMethodInput{})
		requireCode(t, err, domain.ErrCodeValidation)
	})
	t.Run("add: provider customer cannot be created", func(t *testing.T) {
		f := setup()
		f.gw.failOperations = true
		_, err := f.uc.AddPaymentMethod(ctx, customer, domain.PaymentMethodInput{ProviderPaymentMethodID: "pm"})
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("delete: unknown card", func(t *testing.T) {
		err := setup().uc.DeletePaymentMethod(ctx, customer, "nope")
		requireCode(t, err, domain.ErrCodeNotFound)
	})
	t.Run("delete: provider detach failure keeps the card", func(t *testing.T) {
		f := setup()
		f.methods.items["m"] = &domain.PaymentMethod{ID: "m", CustomerID: customer.UserID, ProviderPaymentMethodID: "pm"}
		f.gw.failOperations = true
		requireCode(t, f.uc.DeletePaymentMethod(ctx, customer, "m"), domain.ErrCodeGateway)
		assert.Contains(t, f.methods.items, "m")
	})
	t.Run("delete: legacy card without provider id is only deleted locally", func(t *testing.T) {
		f := setup()
		f.methods.items["m"] = &domain.PaymentMethod{ID: "m", CustomerID: customer.UserID}
		require.NoError(t, f.uc.DeletePaymentMethod(ctx, customer, "m"))
		assert.Empty(t, f.gw.detached)
		assert.NotContains(t, f.methods.items, "m")
	})
	t.Run("list returns only the caller's cards", func(t *testing.T) {
		f := setup()
		f.methods.items["a"] = &domain.PaymentMethod{ID: "a", CustomerID: customer.UserID}
		f.methods.items["b"] = &domain.PaymentMethod{ID: "b", CustomerID: other.UserID}
		list, err := f.uc.ListMyPaymentMethods(ctx, customer)
		require.NoError(t, err)
		require.Len(t, list, 1)
		assert.Equal(t, "a", list[0].ID)
	})
	t.Run("expired provider card is refused", func(t *testing.T) {
		f := setup()
		f.gw.cards["pm"] = "cus_" + customer.UserID
		f.customers.ids[customer.UserID] = "cus_" + customer.UserID
		// the fake gateway reports a card valid until 2034: force expiry via a wrapper
		f.uc = NewUseCases(f.repo, expiredCardGateway{f.gw}, f.methods, f.customers)
		_, err := f.uc.AddPaymentMethod(ctx, customer, domain.PaymentMethodInput{ProviderPaymentMethodID: "pm"})
		requireCode(t, err, domain.ErrCodeValidation)
	})
}

type expiredCardGateway struct{ *fakeGateway }

func (g expiredCardGateway) GetCustomerCard(c context.Context, cus, pm string) (*domain.CardDetails, error) {
	card, err := g.fakeGateway.GetCustomerCard(c, cus, pm)
	if card != nil {
		card.ExpYear = 2000
	}
	return card, err
}

// ensureProviderCustomer and replaceProviderCustomer error branches.
type brokenCustomers struct {
	*fakeCustomers
	failGet, failSave, failReplace bool
}

func (c brokenCustomers) GetProviderCustomerID(ctx context.Context, id string) (string, error) {
	if c.failGet {
		return "", errBoom
	}
	return c.fakeCustomers.GetProviderCustomerID(ctx, id)
}

func (c brokenCustomers) SaveProviderCustomerID(ctx context.Context, id, p string) error {
	if c.failSave {
		return errBoom
	}
	return c.fakeCustomers.SaveProviderCustomerID(ctx, id, p)
}

func (c brokenCustomers) ReplaceProviderCustomerID(ctx context.Context, id, s, r string) error {
	if c.failReplace {
		return errBoom
	}
	return c.fakeCustomers.ReplaceProviderCustomerID(ctx, id, s, r)
}

func TestEnsureProviderCustomer_Failures(t *testing.T) {
	build := func(c brokenCustomers) fixture {
		f := setup()
		c.fakeCustomers = f.customers
		f.uc = NewUseCases(f.repo, f.gw, f.methods, c)
		return f
	}
	t.Run("lookup", func(t *testing.T) {
		_, err := build(brokenCustomers{failGet: true}).uc.CreateCardSetup(ctx, customer)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("save", func(t *testing.T) {
		_, err := build(brokenCustomers{failSave: true}).uc.CreateCardSetup(ctx, customer)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("creation at the provider", func(t *testing.T) {
		f := build(brokenCustomers{})
		f.gw.failOperations = true
		_, err := f.uc.CreateCardSetup(ctx, customer)
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("existing mapping: provider check fails", func(t *testing.T) {
		f := build(brokenCustomers{})
		f.customers.ids[customer.UserID] = "cus_x"
		f.gw.failOperations = true
		_, err := f.uc.CreateCardSetup(ctx, customer)
		requireCode(t, err, domain.ErrCodeGateway)
	})
	t.Run("stale mapping: replacement fails in store", func(t *testing.T) {
		f := build(brokenCustomers{failReplace: true})
		f.customers.ids[customer.UserID] = "legacy_unknown"
		_, err := f.uc.CreateCardSetup(ctx, customer)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("stale mapping drops the cards of the old customer", func(t *testing.T) {
		f := build(brokenCustomers{})
		f.customers.ids[customer.UserID] = "legacy_unknown"
		f.methods.items["m"] = &domain.PaymentMethod{ID: "m", CustomerID: customer.UserID}
		_, err := f.uc.CreateCardSetup(ctx, customer)
		require.NoError(t, err)
		assert.Equal(t, "cus_"+customer.UserID, f.customers.ids[customer.UserID])
		assert.Empty(t, f.methods.items)
	})
}
