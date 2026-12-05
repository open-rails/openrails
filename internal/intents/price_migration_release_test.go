package intents_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/rails"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/stripemock"
)

type stubRailConfigSource struct {
	psp *config.ResolvedPSP
}

func (s stubRailConfigSource) Armed(context.Context, string) (bool, error) { return true, nil }
func (s stubRailConfigSource) RailConfig(context.Context, string, string) (*config.ResolvedPSP, error) {
	return s.psp, nil
}
func (s stubRailConfigSource) CustodianConfig(context.Context, string, string) (*config.ResolvedCustodian, error) {
	return nil, nil
}

type recordedRelease struct {
	inTx      bool
	migration uuid.UUID
	sub       *models.Subscription
	target    uuid.UUID
	at        time.Time
}

type recordingMigrationPushes struct {
	txState  *fakeMigrationDBState
	releases []recordedRelease
}

func (r *recordingMigrationPushes) QueuePush(context.Context, *db.DB, uuid.UUID, *models.Subscription, uuid.UUID, time.Time) error {
	return nil
}

func (r *recordingMigrationPushes) QueueRelease(_ context.Context, _ *db.DB, migration uuid.UUID, sub *models.Subscription, target uuid.UUID, at time.Time) error {
	r.releases = append(r.releases, recordedRelease{
		inTx:      r.txState.txDepth > 0,
		migration: migration,
		sub:       sub,
		target:    target,
		at:        at,
	})
	return nil
}

type fakeMigrationDBState struct {
	merchantID     uuid.UUID
	pspID          uuid.UUID
	productID      uuid.UUID
	fromPrice      gen.BillingPrice
	toPrice        gen.BillingPrice
	toStripePrice  string
	migration      gen.BillingPriceMigration
	sub            gen.BillingSubscription
	pushIntent     *gen.BillingProviderIntent
	pushedStripe   []uuid.UUID
	txDepth        int
	progressWrites map[string]string
	enqueued       []enqueuedIntentCall
}

type enqueuedIntentCall struct {
	intentType     string
	idempotencyKey string
	origin         string
	originReason   string
	payload        []byte
	inTx           bool
}

type fakeMigrationTx struct {
	state *fakeMigrationDBState
	child bool
}

func (tx *fakeMigrationTx) Begin(context.Context) (pgx.Tx, error) {
	tx.state.txDepth++
	return &fakeMigrationTx{state: tx.state, child: true}, nil
}

func (tx *fakeMigrationTx) Commit(context.Context) error {
	if tx.child && tx.state.txDepth > 0 {
		tx.state.txDepth--
	}
	return nil
}

func (tx *fakeMigrationTx) Rollback(context.Context) error {
	if tx.child && tx.state.txDepth > 0 {
		tx.state.txDepth--
	}
	return nil
}

func (tx *fakeMigrationTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("not implemented")
}
func (tx *fakeMigrationTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (tx *fakeMigrationTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (tx *fakeMigrationTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, errors.New("not implemented")
}
func (tx *fakeMigrationTx) Conn() *pgx.Conn { return nil }

func (tx *fakeMigrationTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "RecordProviderIntentProgressIfAbsent") {
		if tx.state.progressWrites == nil {
			tx.state.progressWrites = map[string]string{}
		}
		key, _ := args[0].(string)
		raw, _ := args[1].([]byte)
		var decoded string
		_ = json.Unmarshal(raw, &decoded)
		if _, exists := tx.state.progressWrites[key]; !exists {
			tx.state.progressWrites[key] = decoded
		}
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	return pgconn.NewCommandTag("SELECT 1"), nil
}

func (tx *fakeMigrationTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "ListPushedStripeMigrationMoves"):
		var rows [][]any
		if tx.state.pushIntent != nil {
			p := tx.state.pushIntent
			hasSent := false
			if len(p.ResultEvidence) > 0 {
				var ev map[string]json.RawMessage
				if json.Unmarshal(p.ResultEvidence, &ev) == nil {
					_, hasSent = ev["push_sent_at"]
				}
			}
			if p.Status == intents.StatusSucceeded || p.Status == intents.StatusInFlight || hasSent {
				rows = append(rows, []any{tx.state.sub.ID})
			}
			return &fakeRows{data: rows}, nil
		}
		for _, id := range tx.state.pushedStripe {
			rows = append(rows, []any{id})
		}
		return &fakeRows{data: rows}, nil
	case strings.Contains(sql, "ListPricesWithProductByIDs"):
		ids, _ := args[1].([]uuid.UUID)
		var rows [][]any
		for _, pid := range ids {
			var p gen.BillingPrice
			switch pid {
			case tx.state.fromPrice.ID:
				p = tx.state.fromPrice
			case tx.state.toPrice.ID:
				p = tx.state.toPrice
			default:
				continue
			}
			prod := gen.BillingProduct{
				ID: tx.state.productID, Key: "gold", DisplayName: "Gold",
				CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt, MerchantID: tx.state.merchantID,
			}
			row := append(priceScanValues(p),
				prod.ID, prod.Key, prod.DisplayName, prod.Description, prod.TierGroup,
				prod.TierRank, prod.Archived, prod.CreatedAt, prod.UpdatedAt, prod.MerchantID,
				prod.Revision, prod.CreditGrant, prod.Ownership, prod.DeletedAt,
				prod.RequiredEntitlements, prod.Entitlements,
			)
			rows = append(rows, row)
		}
		return &fakeRows{data: rows}, nil
	case strings.Contains(sql, "ListPricesByIDs"):
		ids, _ := args[1].([]uuid.UUID)
		var rows [][]any
		for _, pid := range ids {
			switch pid {
			case tx.state.fromPrice.ID:
				rows = append(rows, priceScanValues(tx.state.fromPrice))
			case tx.state.toPrice.ID:
				rows = append(rows, priceScanValues(tx.state.toPrice))
			}
		}
		return &fakeRows{data: rows}, nil
	case strings.Contains(sql, "ListPriceMigrationSources"):
		return &fakeRows{data: [][]any{priceScanValues(tx.state.fromPrice)}}, nil
	case strings.Contains(sql, "ListPriceKeyRevisions"):
		return &fakeRows{}, nil
	case strings.Contains(sql, "ListPricePSPBindings"):
		if tx.state.toStripePrice == "" {
			return &fakeRows{}, nil
		}
		ids, _ := args[1].([]uuid.UUID)
		var rows [][]any
		for _, pid := range ids {
			var ref string
			switch pid {
			case tx.state.fromPrice.ID:
				ref = "price_old"
			case tx.state.toPrice.ID:
				ref = tx.state.toStripePrice
			default:
				continue
			}
			priceRef := ref
			rows = append(rows, []any{
				tx.state.merchantID,
				pid,
				tx.state.pspID,
				"stripe",
				(*string)(nil),
				&priceRef,
				(*string)(nil),
				(*string)(nil),
				(*string)(nil),
				[]byte(`{}`),
				(*time.Time)(nil),
				(*time.Time)(nil),
				"seats",
				false,
			})
		}
		return &fakeRows{data: rows}, nil
	case strings.Contains(sql, "CountMigrationCohort"):
		fromID := tx.state.fromPrice.ID
		return &fakeRows{data: [][]any{{
			&fromID,
			string(models.RailStripe),
			string(models.CollectionPolicyProvider),
			tx.state.pspID,
			true,
			"succeeded",
			int64(1),
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected Query: %s", sql)
	}
}

func (tx *fakeMigrationTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "SetConfig"):
		val, _ := args[1].(string)
		return &fakeRow{values: []any{val}}
	case strings.Contains(sql, "GetPriceMigration"):
		fromPub := tx.state.fromPrice.PublicID
		return &fakeRow{values: []any{
			tx.state.migration.MerchantID,
			tx.state.migration.ID,
			tx.state.migration.FromPriceID,
			tx.state.migration.FromProductID,
			tx.state.migration.FromPriceKey,
			tx.state.migration.ToPriceID,
			tx.state.migration.UnitMrr,
			tx.state.migration.EffectiveAt,
			tx.state.migration.NoticeEndsAt,
			tx.state.migration.AcknowledgedShortNotice,
			tx.state.migration.CreatedAt,
			tx.state.migration.CanceledAt,
			&fromPub,
			tx.state.toPrice.PublicID,
			(*string)(nil),
		}}
	case strings.Contains(sql, "CancelPriceMigration"):
		if tx.state.migration.CanceledAt != nil {
			return &fakeRow{err: pgx.ErrNoRows}
		}
		now := args[0].(time.Time)
		tx.state.migration.CanceledAt = &now
		return &fakeRow{values: []any{
			tx.state.migration.MerchantID,
			tx.state.migration.ID,
			tx.state.migration.FromPriceID,
			tx.state.migration.FromProductID,
			tx.state.migration.FromPriceKey,
			tx.state.migration.ToPriceID,
			tx.state.migration.UnitMrr,
			tx.state.migration.EffectiveAt,
			tx.state.migration.NoticeEndsAt,
			tx.state.migration.AcknowledgedShortNotice,
			tx.state.migration.CreatedAt,
			tx.state.migration.CanceledAt,
		}}
	case strings.Contains(sql, "GetSubscriptionByID"):
		return &fakeRow{values: subscriptionScanValues(tx.state.sub)}
	case strings.Contains(sql, "GetPriceByID"):
		id := args[1].(uuid.UUID)
		if id == tx.state.fromPrice.ID {
			return &fakeRow{values: priceScanValues(tx.state.fromPrice)}
		}
		return &fakeRow{values: priceScanValues(tx.state.toPrice)}
	case strings.Contains(sql, "CountAppliedMigrationMoves"):
		return &fakeRow{values: []any{int64(0)}}
	case strings.Contains(sql, "GetProviderIntentByIdempotencyKey"):
		key, _ := args[1].(string)
		if tx.state.pushIntent == nil || tx.state.pushIntent.IdempotencyKey != key {
			return &fakeRow{err: pgx.ErrNoRows}
		}
		return &fakeRow{values: providerIntentScanValues(*tx.state.pushIntent)}
	case strings.Contains(sql, "EnqueueProviderIntent"):
		intentType, _ := args[3].(string)
		payload, _ := args[7].([]byte)
		key, _ := args[8].(string)
		origin, _ := args[10].(string)
		var originReason string
		if ptr, ok := args[11].(*string); ok && ptr != nil {
			originReason = *ptr
		}
		tx.state.enqueued = append(tx.state.enqueued, enqueuedIntentCall{
			intentType:     intentType,
			idempotencyKey: key,
			origin:         origin,
			originReason:   originReason,
			payload:        payload,
			inTx:           tx.state.txDepth > 0,
		})
		// Return err so QueueProviderOperation (which requires a River client)
		// is not invoked on this mock tx after we have verified exact enqueue args.
		return &fakeRow{err: errEnqueueCaptured}
	default:
		return &fakeRow{err: fmt.Errorf("unexpected QueryRow: %s", sql)}
	}
}

var errEnqueueCaptured = errors.New("enqueue captured")

func priceScanValues(p gen.BillingPrice) []any {
	return []any{
		p.ID, p.ProductID, p.Kind, p.Amount, p.Currency, p.Archived, p.CreatedAt, p.UpdatedAt,
		p.MerchantID, p.AccessDurationHours, p.Key, p.Revision, p.CustomerAmount, p.BillingIntervalHours,
		p.Quantity, p.DeletedAt, p.PublicID, p.ProviderOwned, p.ProviderPspID, p.ProviderSnapshot,
		p.BillingIntervalMonths, p.ProviderAccessDefault, p.SellVia, p.MeterKey, p.MeteredTerms, p.Edits,
	}
}

func providerIntentScanValues(i gen.BillingProviderIntent) []any {
	return []any{
		i.ID, i.MerchantID, i.Rail, i.IntentType, i.SubscriptionID, i.PaymentID, i.PriceID,
		i.Payload, i.IdempotencyKey, i.Status, i.Attempts, i.NextAttemptAt, i.LeaseExpiresAt,
		i.Origin, i.OriginReason, i.Actor, i.LastFailureReason, i.ExpiresAt, i.ResultEvidence,
		i.CreatedAt, i.ExecutedAt, i.UpdatedAt, i.PspID, i.CustodianID, i.Subject, i.Credential,
		i.DestructiveActionID, i.SentAttempt, i.ApprovedAt, i.ApprovedBy, i.ApprovalReason,
		i.CanceledAt, i.CanceledBy, i.CancelReason, i.AdmittedAt, i.BlockedBy, i.CustomerID,
		i.InvoiceID, i.CheckoutSessionID, i.Amount, i.Currency, i.Reference, i.TransactionID,
		i.RailState, i.BoundAt, i.ClaimToken, i.Irreversible,
	}
}

func subscriptionScanValues(s gen.BillingSubscription) []any {
	return []any{
		s.ID, s.PriceID, s.ProductID, s.Status, s.Rail, s.CollectionPolicy, s.CardSubscription,
		s.RailSubscriptionID, s.PaymentMethodID, s.CurrentPeriodStartsAt, s.CurrentPeriodEndsAt,
		s.StartedAt, s.EndedAt, s.CanceledAt, s.CancelType, s.ProviderOrderRef, s.CreatedAt,
		s.UpdatedAt, s.TierGroup, s.DeletionScheduledAt, s.MerchantID, s.CustomerID, s.PspID,
		s.DeletedAt, s.RowVersion, s.AccessDurationHoursSnapshot, s.Quantity, s.ProviderAccessDefaultSnapshot,
		s.RailSubscriptionKey, s.CheckoutSessionID, s.UnverifiedReason, s.ProviderEndedAt, s.ProviderReadAt,
		s.TermsSource, s.TermsPriceID, s.TermsAmount, s.TermsCurrency, s.TermsCadenceHours,
		s.TermsCadenceMonths, s.TermsAnchorAt, s.TermsDueAt, s.RailState, s.PendingFromPriceID,
		s.PendingPriceID, s.PendingQuantity, s.PendingEffectiveAt, s.PendingAt, s.TierChangeReceipt,
	}
}

type fakeRow struct {
	values []any
	err    error
}

func (r *fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan count mismatch: got %d, want %d", len(dest), len(r.values))
	}
	for i := range dest {
		dv := reflect.ValueOf(dest[i])
		if dv.Kind() != reflect.Pointer {
			return fmt.Errorf("dest[%d] not pointer", i)
		}
		if r.values[i] == nil {
			dv.Elem().SetZero()
			continue
		}
		sv := reflect.ValueOf(r.values[i])
		if sv.Type().AssignableTo(dv.Elem().Type()) {
			dv.Elem().Set(sv)
			continue
		}
		return fmt.Errorf("cannot assign %T to %T at col %d", r.values[i], dest[i], i)
	}
	return nil
}

type fakeRows struct {
	pgx.Rows
	data [][]any
	idx  int
}

func (r *fakeRows) Close()                                       {}
func (r *fakeRows) Err() error                                   { return nil }
func (r *fakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *fakeRows) Scan(dest ...any) error { return (&fakeRow{values: r.data[r.idx-1]}).Scan(dest...) }
func (r *fakeRows) Values() ([]any, error) { return r.data[r.idx-1], nil }
func (r *fakeRows) RawValues() [][]byte    { return nil }
func (r *fakeRows) Conn() *pgx.Conn        { return nil }

type migrationReleaseHarness struct {
	ctx        context.Context
	clock      *clockwork.FakeClock
	mock       *stripemock.Mock
	stripeRail *striperail.Rail
	target     rails.PSPTarget
	state      *fakeMigrationDBState
	db         *db.DB
	pushes     *recordingMigrationPushes
	svc        *subscriptions.PriceMigrationService
	handler    *intents.PriceMigrationReleaseHandler
	remoteSub  string
	scheduleID string
}

func newMigrationReleaseHarness(t *testing.T, writeMode controls.Mode) *migrationReleaseHarness {
	t.Helper()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mock := stripemock.NewUnstarted(stripemock.Options{Clock: clock.Now})

	mid, pspID, prodID := uuid.New(), uuid.New(), uuid.New()
	fromPriceID, toPriceID := uuid.New(), uuid.New()
	migrationID, subID, customerID := uuid.New(), uuid.New(), uuid.New()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")
	acct := "acct_" + suffix
	key := "sk_test_acct_" + suffix

	// Seed the pushed Stripe schedule using a Full client first, then attach
	// the requested writeMode client for the release test.
	seedClients := stripeapi.NewWiredFactory(mock, controls.Fixed(controls.Full))
	seedClients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	cfgSrc := stubRailConfigSource{psp: &config.ResolvedPSP{
		ID:        pspID,
		Rail:      models.RailStripe,
		AccountID: acct,
		Stripe:    &config.StripeRailConfig{SecretKey: key},
	}}
	seedRail := striperail.New(striperail.Deps{
		RailConfigsFn: func() railresolve.Source { return cfgSrc },
		StripeClients: seedClients,
	})

	mock.AddPrice(stripemock.Price{ID: "price_old", Product: "prod_1", Amount: 1000, Interval: "month"})
	mock.AddPrice(stripemock.Price{ID: "price_new", Product: "prod_1", Amount: 1500, Interval: "month"})
	cus := mock.AddCustomer("alice@example.com", "Alice", nil)
	pm := mock.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	remoteSub := mock.AddSubscription(cus, pm, "price_old", 1000, start, end)

	ctx := merchant.WithID(t.Context(), billing.MerchantID(mid))
	target := rails.PSPTarget{MerchantID: billing.MerchantID(mid), ID: pspID, Rail: models.RailStripe}
	months := 1
	require.NoError(t, seedRail.PushPriceMigration(ctx, target, rails.PriceMigrationPushRequest{
		Subscription: &models.Subscription{
			ID:                    subID,
			MerchantID:            mid,
			PspID:                 pspID,
			Rail:                  models.RailStripe,
			RailSubscriptionID:    remoteSub,
			CurrentPeriodStartsAt: &start,
			CurrentPeriodEndsAt:   &end,
		},
		SourceProviderRef:     "price_old",
		TargetProviderRef:     "price_new",
		BillingIntervalMonths: &months,
		IdempotencyKey:        migrationID.String() + ":" + subID.String(),
	}))
	scheduleID, _ := mock.Subscription(remoteSub)["schedule"].(string)
	require.NotEmpty(t, scheduleID)

	clients := stripeapi.NewWiredFactory(mock, controls.Fixed(writeMode))
	clients.RegisterPosture("hosted/"+suffix, mid, pspID, acct, key)
	stripeRail := striperail.New(striperail.Deps{
		RailConfigsFn: func() railresolve.Source { return cfgSrc },
		StripeClients: clients,
	})
	railReg := rails.NewRegistry(stripeRail)

	state := &fakeMigrationDBState{
		merchantID:    mid,
		pspID:         pspID,
		productID:     prodID,
		toStripePrice: "price_new",
		fromPrice: gen.BillingPrice{
			ID: fromPriceID, ProductID: prodID, MerchantID: mid, PublicID: "prc_old",
			Kind: "recurring", Amount: ptrInt64(10000000), Currency: ptrStr("USD"), Key: "monthly_v1",
			BillingIntervalMonths: ptrInt32(1), ProviderOwned: true, CreatedAt: start, UpdatedAt: start,
		},
		toPrice: gen.BillingPrice{
			ID: toPriceID, ProductID: prodID, MerchantID: mid, PublicID: "prc_new",
			Kind: "recurring", Amount: ptrInt64(15000000), Currency: ptrStr("USD"), Key: "monthly_v2",
			BillingIntervalMonths: ptrInt32(1), ProviderOwned: true, CreatedAt: start, UpdatedAt: start,
		},
		migration: gen.BillingPriceMigration{
			MerchantID: mid, ID: migrationID, FromPriceID: &fromPriceID, ToPriceID: toPriceID,
			EffectiveAt: end, CreatedAt: now.Add(-time.Hour),
		},
		sub: gen.BillingSubscription{
			ID: subID, MerchantID: mid, CustomerID: customerID, ProductID: prodID, PriceID: &fromPriceID,
			PspID: pspID, Rail: string(models.RailStripe), CollectionPolicy: string(models.CollectionPolicyProvider),
			Status: string(models.StatusActive), RailSubscriptionID: &remoteSub,
			CurrentPeriodStartsAt: &start, CurrentPeriodEndsAt: &end, StartedAt: &start, CreatedAt: start, UpdatedAt: start,
		},
		pushedStripe: []uuid.UUID{subID},
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	database := db.NewWithPgxTx(logger, &fakeMigrationTx{state: state})
	pushes := &recordingMigrationPushes{txState: state}
	svc := subscriptions.NewPriceMigrationService(
		database,
		catalog.NewPriceService(database),
		subscriptions.NewSubscriptionRepo(database),
		nil,
		railReg,
		clock,
	).WithPushes(pushes)
	handler := intents.NewPriceMigrationReleaseHandler(database, svc, clock)

	return &migrationReleaseHarness{
		ctx: ctx, clock: clock, mock: mock, stripeRail: stripeRail, target: target,
		state: state, db: database, pushes: pushes, svc: svc, handler: handler,
		remoteSub: remoteSub, scheduleID: scheduleID,
	}
}

func ptrInt32(v int32) *int32 { return &v }
func ptrInt64(v int64) *int64 { return &v }
func ptrStr(v string) *string { return &v }

func TestPriceMigrationCancelQueuesReleaseAndReleasesStripeSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)

	res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)
	require.Equal(t, 1, res.Canceled)
	require.Empty(t, res.RailReleaseRequired, "automatic release intent covers pushed Stripe subscriptions")
	require.NotNil(t, res.RailReleaseRequired, "wire field remains an empty slice, not null")
	require.NotNil(t, res.PriceMigration.CanceledAt)

	// Cancel enqueued the release inside its DB transaction.
	require.Len(t, h.pushes.releases, 1)
	queued := h.pushes.releases[0]
	require.True(t, queued.inTx, "price_migration_release must be enqueued inside the cancel transaction")
	require.Equal(t, h.state.migration.ID, queued.migration)
	require.Equal(t, h.state.sub.ID, queued.sub.ID)
	require.Equal(t, h.state.toPrice.ID, queued.target)

	// Verify PriceMigrationPushes.QueueRelease uses the deterministic idempotency key and intent type.
	err = (intents.PriceMigrationPushes{}).QueueRelease(h.ctx, h.db, queued.migration, queued.sub, queued.target, queued.at)
	require.ErrorIs(t, err, errEnqueueCaptured)
	require.Len(t, h.state.enqueued, 1)
	wantKey := fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID)
	require.Equal(t, intents.TypePriceMigrationRelease, h.state.enqueued[0].intentType)
	require.Equal(t, wantKey, h.state.enqueued[0].idempotencyKey)
	require.Equal(t, string(intents.OriginAdmin), h.state.enqueued[0].origin)

	// Relevance check passes for the canceled migration.
	intentRow := gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     h.state.merchantID,
		Rail:           string(models.RailStripe),
		IntentType:     intents.TypePriceMigrationRelease,
		SubscriptionID: &h.state.sub.ID,
		PriceID:        &h.state.toPrice.ID,
		PspID:          &h.state.pspID,
		Payload:        h.state.enqueued[0].payload,
		IdempotencyKey: wantKey,
		Origin:         string(intents.OriginAdmin),
	}
	rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
	require.NoError(t, err)
	require.True(t, rel.Applicable)

	// Execute releases the schedule on Stripe and records schedule_id durably.
	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
	require.Equal(t, "released", out.Evidence["resolution"])
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])
	require.Equal(t, "released", out.Evidence["status"])
	require.Equal(t, h.scheduleID, h.state.progressWrites["schedule_id"])

	// Stripe mock reflects the released schedule and detached subscription.
	require.Nil(t, h.mock.Subscription(h.remoteSub)["schedule"])
	require.Equal(t, "released", h.mock.Schedule(h.scheduleID)["status"])
	releaseCalls := h.mock.Submitted("/v1/subscription_schedules/" + h.scheduleID + "/release")
	require.Len(t, releaseCalls, 1)
	require.Equal(t, wantKey, releaseCalls[0].IdempotencyKey)

	// A second Cancel() stops nothing and queues no duplicate releases.
	again, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)
	require.Zero(t, again.Canceled)
	require.Empty(t, again.RailReleaseRequired)
	require.Len(t, h.pushes.releases, 1)
}

func TestPriceMigrationReleaseRespectsReadOnlyPostureAndControls(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.ReadOnly)

	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)
	require.Len(t, h.pushes.releases, 1)

	payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
	require.NoError(t, err)
	intentRow := gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     h.state.merchantID,
		Rail:           string(models.RailStripe),
		IntentType:     intents.TypePriceMigrationRelease,
		SubscriptionID: &h.state.sub.ID,
		PriceID:        &h.state.toPrice.ID,
		PspID:          &h.state.pspID,
		Payload:        payload,
		IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
		Origin:         string(intents.OriginAdmin),
	}

	// Runner's holds.Controls gate holds the intent under readonly, and allows
	// admin-origin release under limited and full.
	require.NotEmpty(t, intents.MerchantHolds(h.ctx, intentRow, controls.Controls{Writes: controls.ReadOnly, BookArmed: true}))
	require.Empty(t, intents.MerchantHolds(h.ctx, intentRow, controls.Controls{Writes: controls.Limited, BookArmed: true}))
	require.Empty(t, intents.MerchantHolds(h.ctx, intentRow, controls.Controls{Writes: controls.Full, BookArmed: true}))

	// Defense in depth: direct Execute under a readonly stripeapi posture parks
	// cleanly and never sends a mutating release call to Stripe.
	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeParked, out.Class, "reason=%s", out.Reason)
	require.Contains(t, out.Reason, "readonly")
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationReleaseVerifyAndAmbiguousRecovery(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)

	payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
	require.NoError(t, err)
	intentRow := gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     h.state.merchantID,
		Rail:           string(models.RailStripe),
		IntentType:     intents.TypePriceMigrationRelease,
		SubscriptionID: &h.state.sub.ID,
		PriceID:        &h.state.toPrice.ID,
		PspID:          &h.state.pspID,
		Payload:        payload,
		IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
		Origin:         string(intents.OriginAdmin),
	}

	// Simulate an ambiguous 500 on release POST: handler must return Ambiguous
	// with schedule_id captured in evidence so Verify can inspect it.
	failOnce := true
	h.mock.Intercept(func(req *http.Request) bool {
		return failOnce && req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/release")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		failOnce = false
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary upstream failure"}}`)),
		}, nil
	})

	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeAmbiguous, out.Class)
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])

	ev, err := json.Marshal(out.Evidence)
	require.NoError(t, err)
	intentRow.ResultEvidence = ev

	// Verify reads GetScheduleState: schedule is still active & attached -> Retryable.
	verifyOut := h.handler.Verify(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeRetryable, verifyOut.Class, "reason=%s", verifyOut.Reason)

	// Now Execute succeeds and releases the schedule.
	out = h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)

	// Verify reads GetScheduleState: schedule is released & detached -> Succeeded.
	verifyOut = h.handler.Verify(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, verifyOut.Class)
	require.Equal(t, "released", verifyOut.Evidence["status"])

	// Verify also treats canceled and detached schedules as Succeeded.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"canceled schedule", `{"id":"` + h.scheduleID + `","status":"canceled","subscription":"` + h.remoteSub + `"}`},
		{"detached schedule", `{"id":"` + h.scheduleID + `","status":"active","subscription":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			active := true
			h.mock.Intercept(func(req *http.Request) bool {
				return active && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
			}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
				active = false
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			res := h.handler.Verify(h.ctx, intentRow)
			require.Equal(t, intents.OutcomeSucceeded, res.Class, "reason=%s", res.Reason)
		})
	}
}

func TestPriceMigrationReleaseSkipsOtherOperationsSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)

	// Re-tag the schedule as belonging to a tier change.
	_, err = h.stripeRail.SetSchedulePhases(h.ctx, h.target, rails.StripeSchedulePhasesParams{
		ScheduleID: h.scheduleID,
		Key:        "tier_change_other_op",
		Current: rails.StripeSchedulePhase{
			PriceID:   "price_old",
			StartDate: h.state.sub.CurrentPeriodStartsAt.Unix(),
			EndDate:   h.state.sub.CurrentPeriodEndsAt.Unix(),
			Quantity:  1,
		},
		NewPriceID: "price_new",
	})
	require.NoError(t, err)

	payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
	require.NoError(t, err)
	intentRow := gen.BillingProviderIntent{
		ID:             uuid.New(),
		MerchantID:     h.state.merchantID,
		Rail:           string(models.RailStripe),
		IntentType:     intents.TypePriceMigrationRelease,
		SubscriptionID: &h.state.sub.ID,
		PriceID:        &h.state.toPrice.ID,
		PspID:          &h.state.pspID,
		Payload:        payload,
		IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
		Origin:         string(intents.OriginAdmin),
	}

	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)
	require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationCancelPopulatesRailReleaseRequiredWhenUnwired(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	// Remove the rail registry so no automatic releaser is available.
	h.svc.SetRails(nil)

	res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)
	require.Equal(t, 1, res.Canceled)
	require.Equal(t, []billing.SubscriptionID{billing.SubscriptionID(h.state.sub.ID)}, res.RailReleaseRequired)
	require.Empty(t, h.pushes.releases)
}

func TestPriceMigrationReleaseLegacyUntaggedSchedules(t *testing.T) {
	t.Run("releases untagged schedule matching target price", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
		require.NoError(t, err)

		// Serve the schedule without openrails_price_migration metadata (legacy shape).
		stripMetadata := func(req *http.Request, serve func() *http.Response) (*http.Response, error) {
			resp := serve()
			raw, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return resp, err
			}
			var obj map[string]any
			if json.Unmarshal(raw, &obj) == nil {
				obj["metadata"] = map[string]any{}
				if b, mErr := json.Marshal(obj); mErr == nil {
					raw = b
				}
			}
			resp.Body = io.NopCloser(strings.NewReader(string(raw)))
			resp.ContentLength = int64(len(raw))
			return resp, nil
		}
		h.mock.Intercept(func(req *http.Request) bool {
			return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
		}, stripMetadata)

		payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
		require.NoError(t, err)
		intentRow := gen.BillingProviderIntent{
			ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
			IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
			PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
			IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
			Origin:         string(intents.OriginAdmin),
		}

		out := h.handler.Execute(h.ctx, intentRow)
		require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
		require.Equal(t, "released", out.Evidence["resolution"])
		require.Len(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"), 1)
		require.Nil(t, h.mock.Subscription(h.remoteSub)["schedule"])
	})

	for _, tc := range []struct {
		name string
		body func(scheduleID, remoteSub string, start, end int64) string
	}{
		{
			name: "refuses untagged schedule targeting different price",
			body: func(scheduleID, remoteSub string, start, end int64) string {
				return fmt.Sprintf(`{"id":%q,"status":"active","subscription":%q,"metadata":{},"phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_old","quantity":1}]},{"start_date":%d,"end_date":%d,"items":[{"price":"price_other","quantity":1}]}]}`,
					scheduleID, remoteSub, start, end, end, end+2592000)
			},
		},
		{
			name: "refuses untagged schedule with fewer than two phases",
			body: func(scheduleID, remoteSub string, start, end int64) string {
				return fmt.Sprintf(`{"id":%q,"status":"active","subscription":%q,"metadata":{},"phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_old","quantity":1}]}]}`,
					scheduleID, remoteSub, start, end)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMigrationReleaseHarness(t, controls.Full)
			_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
			require.NoError(t, err)

			start := h.state.sub.CurrentPeriodStartsAt.Unix()
			end := h.state.sub.CurrentPeriodEndsAt.Unix()
			body := tc.body(h.scheduleID, h.remoteSub, start, end)
			h.mock.Intercept(func(req *http.Request) bool {
				return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
			}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Request:    req,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})

			payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
			require.NoError(t, err)
			intentRow := gen.BillingProviderIntent{
				ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
				IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
				PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
				IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
				Origin:         string(intents.OriginAdmin),
			}

			out := h.handler.Execute(h.ctx, intentRow)
			require.Equal(t, intents.OutcomeSucceeded, out.Class)
			require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
			require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
			require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
		})
	}
}

func TestPriceMigrationReleaseSkipsOtherPriceMigrationSchedule(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)

	otherMigrationKey := uuid.NewString() + ":" + h.state.sub.ID.String()
	start := h.state.sub.CurrentPeriodStartsAt.Unix()
	end := h.state.sub.CurrentPeriodEndsAt.Unix()
	// Same target Stripe price ("price_new"), but metadata names a different migration.
	body := fmt.Sprintf(`{"id":%q,"status":"active","subscription":%q,"metadata":{"openrails_price_migration":%q},"phases":[{"start_date":%d,"end_date":%d,"items":[{"price":"price_old","quantity":1}]},{"start_date":%d,"end_date":%d,"items":[{"price":"price_new","quantity":1}]}]}`,
		h.scheduleID, h.remoteSub, otherMigrationKey, start, end, end, end+2592000)
	h.mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/subscription_schedules/"+h.scheduleID)
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(body)),
		}, nil
	})

	payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
	require.NoError(t, err)
	intentRow := gen.BillingProviderIntent{
		ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
		IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
		PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
		IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
		Origin:         string(intents.OriginAdmin),
	}

	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class)
	require.Equal(t, "schedule_owned_by_other", out.Evidence["resolution"])
	require.Empty(t, h.mock.Submitted("/v1/subscription_schedules/"+h.scheduleID+"/release"))
	require.Equal(t, h.scheduleID, h.mock.Subscription(h.remoteSub)["schedule"])
}

func TestPriceMigrationCancelRaceAndCrashedPush(t *testing.T) {
	t.Run("in_flight push queues release and CheckRelevance waits until push finishes", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		pushKey := fmt.Sprintf("price_migration_push:%s:%s", h.state.migration.ID, h.state.sub.ID)
		h.state.pushIntent = &gen.BillingProviderIntent{
			ID:             uuid.New(),
			MerchantID:     h.state.merchantID,
			Rail:           string(models.RailStripe),
			IntentType:     intents.TypePriceMigrationPush,
			SubscriptionID: &h.state.sub.ID,
			PriceID:        &h.state.toPrice.ID,
			PspID:          &h.state.pspID,
			IdempotencyKey: pushKey,
			Status:         intents.StatusInFlight,
			Origin:         string(intents.OriginAdmin),
		}

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		require.Len(t, h.pushes.releases, 1, "Cancel must queue release when paired push is in_flight")

		payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
		require.NoError(t, err)
		intentRow := gen.BillingProviderIntent{
			ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
			IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
			PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
			IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
			Origin:         string(intents.OriginAdmin),
		}

		rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.Equal(h.clock.Now().Add(5*time.Second)), "release must wait while paired push is in_flight (got %v)", rel.Until)
		require.Contains(t, rel.Reason, "in-flight")

		// Once the paired push finishes, CheckRelevance no longer waits.
		h.state.pushIntent.Status = intents.StatusSucceeded
		rel, err = h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.IsZero())
	})

	t.Run("failed_retryable push with push_sent_at queues release and runs immediately", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		pushKey := fmt.Sprintf("price_migration_push:%s:%s", h.state.migration.ID, h.state.sub.ID)
		h.state.pushIntent = &gen.BillingProviderIntent{
			ID:             uuid.New(),
			MerchantID:     h.state.merchantID,
			Rail:           string(models.RailStripe),
			IntentType:     intents.TypePriceMigrationPush,
			SubscriptionID: &h.state.sub.ID,
			PriceID:        &h.state.toPrice.ID,
			PspID:          &h.state.pspID,
			IdempotencyKey: pushKey,
			Status:         intents.StatusFailedRetryable,
			ResultEvidence: []byte(`{"push_sent_at":"2026-12-10T11:59:00Z"}`),
			Origin:         string(intents.OriginAdmin),
		}

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		require.Len(t, h.pushes.releases, 1, "Cancel must queue release when paired push recorded push_sent_at")

		payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
		require.NoError(t, err)
		intentRow := gen.BillingProviderIntent{
			ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
			IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
			PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
			IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
			Origin:         string(intents.OriginAdmin),
		}

		rel, err := h.handler.CheckRelevance(h.ctx, intentRow)
		require.NoError(t, err)
		require.True(t, rel.Applicable)
		require.True(t, rel.Until.IsZero())

		out := h.handler.Execute(h.ctx, intentRow)
		require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
		require.Nil(t, h.mock.Subscription(h.remoteSub)["schedule"])
	})

	t.Run("pending unsent push does not queue release", func(t *testing.T) {
		h := newMigrationReleaseHarness(t, controls.Full)
		pushKey := fmt.Sprintf("price_migration_push:%s:%s", h.state.migration.ID, h.state.sub.ID)
		h.state.pushIntent = &gen.BillingProviderIntent{
			ID:             uuid.New(),
			MerchantID:     h.state.merchantID,
			Rail:           string(models.RailStripe),
			IntentType:     intents.TypePriceMigrationPush,
			SubscriptionID: &h.state.sub.ID,
			PriceID:        &h.state.toPrice.ID,
			PspID:          &h.state.pspID,
			IdempotencyKey: pushKey,
			Status:         intents.StatusPending,
			Origin:         string(intents.OriginAdmin),
		}

		res, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
		require.NoError(t, err)
		require.Empty(t, res.RailReleaseRequired)
		require.Empty(t, h.pushes.releases, "unsent pending push is superseded on its own and needs no release")
	})
}

func TestPriceMigrationReleaseTreats404OnReleaseAsAlreadyReleased(t *testing.T) {
	h := newMigrationReleaseHarness(t, controls.Full)
	_, err := h.svc.Cancel(h.ctx, billing.PriceMigrationID(h.state.migration.ID))
	require.NoError(t, err)

	h.mock.Intercept(func(req *http.Request) bool {
		return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/release")
	}, func(req *http.Request, _ func() *http.Response) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    req,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","code":"resource_missing","message":"No such subscription schedule"}}`)),
		}, nil
	})

	payload, err := json.Marshal(intents.PriceMigrationReleasePayload{PriceMigrationID: h.state.migration.ID})
	require.NoError(t, err)
	intentRow := gen.BillingProviderIntent{
		ID: uuid.New(), MerchantID: h.state.merchantID, Rail: string(models.RailStripe),
		IntentType: intents.TypePriceMigrationRelease, SubscriptionID: &h.state.sub.ID,
		PriceID: &h.state.toPrice.ID, PspID: &h.state.pspID, Payload: payload,
		IdempotencyKey: fmt.Sprintf("price_migration_release:%s:%s", h.state.migration.ID, h.state.sub.ID),
		Origin:         string(intents.OriginAdmin),
	}

	out := h.handler.Execute(h.ctx, intentRow)
	require.Equal(t, intents.OutcomeSucceeded, out.Class, "reason=%s", out.Reason)
	require.Equal(t, "already_released", out.Evidence["resolution"])
	require.Equal(t, h.scheduleID, out.Evidence["schedule_id"])
}
