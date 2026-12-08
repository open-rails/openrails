package checkout

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
)

type recordedEvent struct {
	EventType   string
	SubjectType string
	SubjectID   string
	Data        []byte
}

type fakeSessionEventDB struct {
	pgx.Tx
	lines  []gen.BillingCheckoutSessionLine
	psps   []gen.BillingPsp
	issuer string
	events []recordedEvent
}

func (f *fakeSessionEventDB) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeSessionEventDB) Commit(context.Context) error          { return nil }
func (f *fakeSessionEventDB) Rollback(context.Context) error        { return nil }

func (f *fakeSessionEventDB) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO billing.eventlog_events") {
		// AppendEventLogEvents args: merchant_id, ids, sources, event_types, versions, occurred_ats, subject_types, subject_ids, datas
		eventTypes := args[3].([]string)
		subjectTypes := args[6].([]string)
		subjectIDs := args[7].([]string)
		datas := args[8].([][]byte)
		for i := range eventTypes {
			f.events = append(f.events, recordedEvent{
				EventType:   eventTypes[i],
				SubjectType: subjectTypes[i],
				SubjectID:   subjectIDs[i],
				Data:        append([]byte(nil), datas[i]...),
			})
		}
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func (f *fakeSessionEventDB) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	switch {
	case strings.Contains(sql, "FROM billing.checkout_session_lines"):
		return &fakeLineRows{items: f.lines, idx: -1}, nil
	case strings.Contains(sql, "FROM billing.psps"):
		return &fakePSPRows{items: f.psps, idx: -1}, nil
	default:
		return &fakeEmptyRows{}, nil
	}
}

func (f *fakeSessionEventDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "FROM billing.psps"):
		wantID := args[0].(uuid.UUID)
		for _, p := range f.psps {
			if p.ID == wantID {
				pCopy := p
				return &fakePSPRow{psp: &pCopy}
			}
		}
		return &fakePSPRow{err: pgx.ErrNoRows}
	case strings.Contains(sql, "account_issuer"):
		return &fakeSingleRow{val: f.issuer}
	default:
		// event_notices / webhook dispatch checks (e.g. SELECT EXISTS / count / id)
		return &fakeSingleRow{err: pgx.ErrNoRows}
	}
}

type fakeSingleRow struct {
	val any
	err error
}

func (r *fakeSingleRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch d := dest[0].(type) {
	case *string:
		*d, _ = r.val.(string)
	case *bool:
		*d, _ = r.val.(bool)
	}
	return nil
}

type fakePSPRow struct {
	psp *gen.BillingPsp
	err error
}

func (r *fakePSPRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	p := r.psp
	*(dest[0].(*uuid.UUID)) = p.ID
	*(dest[1].(*uuid.UUID)) = p.MerchantID
	*(dest[2].(*string)) = p.Key
	*(dest[3].(*string)) = p.Rail
	*(dest[4].(*string)) = p.Environment
	*(dest[5].(*string)) = p.AccountID
	*(dest[6].(**time.Time)) = p.CredentialsValidatedAt
	*(dest[7].(**string)) = p.WebhookEndpointID
	*(dest[8].(*time.Time)) = p.CreatedAt
	*(dest[9].(*time.Time)) = p.UpdatedAt
	*(dest[10].(**string)) = p.CredentialFingerprint
	*(dest[11].(**time.Time)) = p.CredentialDuplicateAt
	*(dest[12].(**time.Time)) = p.SupersededAt
	*(dest[13].(*bool)) = p.Live
	*(dest[14].(**string)) = p.WebhookDigest
	return nil
}

type fakeEmptyRows struct {
	pgx.Rows
}

func (*fakeEmptyRows) Close()     {}
func (*fakeEmptyRows) Err() error { return nil }
func (*fakeEmptyRows) Next() bool { return false }

type fakeLineRows struct {
	fakeEmptyRows
	items []gen.BillingCheckoutSessionLine
	idx   int
}

func (r *fakeLineRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}

func (r *fakeLineRows) Scan(dest ...any) error {
	l := r.items[r.idx]
	*(dest[0].(*uuid.UUID)) = l.MerchantID
	*(dest[1].(*uuid.UUID)) = l.CheckoutSessionID
	*(dest[2].(*int32)) = l.Position
	*(dest[3].(*uuid.UUID)) = l.PriceID
	*(dest[4].(*uuid.UUID)) = l.ProductID
	*(dest[5].(*string)) = l.Description
	*(dest[6].(**int32)) = l.Quantity
	*(dest[7].(*int64)) = l.UnitAmount
	*(dest[8].(*int64)) = l.Amount
	*(dest[9].(*string)) = l.Ownership
	*(dest[10].(**string)) = l.ClaimKey
	*(dest[11].(**int32)) = l.BillingIntervalHours
	*(dest[12].(**int32)) = l.BillingIntervalMonths
	*(dest[13].(**int32)) = l.AccessDurationHours
	*(dest[14].(*[]byte)) = l.CreditGrant
	*(dest[15].(*bool)) = l.ProviderAccessDefault
	*(dest[16].(*int64)) = l.DiscountAmount
	*(dest[17].(*int64)) = l.TaxAmount
	*(dest[18].(*int64)) = l.TaxInclusiveAmount
	return nil
}

type fakePSPRows struct {
	fakeEmptyRows
	items []gen.BillingPsp
	idx   int
}

func (r *fakePSPRows) Next() bool {
	r.idx++
	return r.idx < len(r.items)
}

func (r *fakePSPRows) Scan(dest ...any) error {
	return (&fakePSPRow{psp: &r.items[r.idx]}).Scan(dest...)
}

func TestSessionEventsEmitEnrichedPayload(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	sid := uuid.New()
	invID := uuid.New()
	prod1 := uuid.New()
	prod2 := uuid.New()
	livePSPID := uuid.New()
	testPSPID := uuid.New()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	openedAt := now.Add(30 * time.Second)
	submittedAt := now.Add(60 * time.Second)
	total := int64(19_990_000)
	usd := "USD"
	ipCountry := "FR"
	billingCountry := "DE"
	source := "newsletter"
	campaign := "winter-2026"

	fakeDB := &fakeSessionEventDB{
		issuer: "https://auth.example",
		lines: []gen.BillingCheckoutSessionLine{
			{MerchantID: mid, CheckoutSessionID: sid, Position: 0, ProductID: prod1},
			{MerchantID: mid, CheckoutSessionID: sid, Position: 1, ProductID: prod2},
			{MerchantID: mid, CheckoutSessionID: sid, Position: 2, ProductID: prod1}, // duplicate deduplicated
		},
		psps: []gen.BillingPsp{
			{ID: livePSPID, MerchantID: mid, Rail: "stripe", Environment: "live", Live: true},
			{ID: testPSPID, MerchantID: mid, Rail: "nmi", Environment: "test", Live: false},
		},
	}
	q := gen.New(fakeDB)

	// 1. checkout.session.created: IP country, attribution, product_ids, livemode from merchant PSPs; no opened/submitted/invoice_id.
	createdRow := gen.BillingCheckoutSession{
		MerchantID:          mid,
		ID:                  sid,
		CustomerID:          &cid,
		Currency:            &usd,
		Total:               &total,
		IpCountry:           &ipCountry,
		AttributionSource:   &source,
		AttributionCampaign: &campaign,
	}
	require.NoError(t, sessionEvent(context.Background(), q, createdRow, billing.HostEventCheckoutSessionCreated, nil, nil, now))

	// 2. checkout.session.completed: opened_at, submitted_at, billing_country overrides ip_country, invoice_id set, livemode from charge PSP (test -> false).
	completedRow := createdRow
	completedRow.OpenedAt = &openedAt
	completedRow.SubmittedAt = &submittedAt
	completedRow.BillingCountry = &billingCountry
	require.NoError(t, sessionEvent(context.Background(), q, completedRow, billing.HostEventCheckoutSessionCompleted, &invID, &testPSPID, now.Add(2*time.Minute)))

	// 3. checkout.session.expired: opened_at set, no attribution, no country, live PSP on session -> livemode true.
	expiredRow := gen.BillingCheckoutSession{
		MerchantID: mid,
		ID:         sid,
		CustomerID: &cid,
		Currency:   &usd,
		Total:      &total,
		OpenedAt:   &openedAt,
		PspID:      &livePSPID,
	}
	require.NoError(t, sessionEvent(context.Background(), q, expiredRow, billing.HostEventCheckoutSessionExpired, nil, nil, now.Add(24*time.Hour)))

	require.Len(t, fakeDB.events, 3)

	decode := func(ev recordedEvent) billing.CheckoutSessionHostEvent {
		t.Helper()
		wireRaw, err := eventlog.WireData(currency.Registry{}, ev.Data)
		require.NoError(t, err)
		var out billing.CheckoutSessionHostEvent
		require.NoError(t, json.Unmarshal(wireRaw, &out))
		return out
	}

	// Verify checkout.session.created
	require.Equal(t, string(billing.HostEventCheckoutSessionCreated), fakeDB.events[0].EventType)
	created := decode(fakeDB.events[0])
	require.Equal(t, billing.CheckoutSessionID(sid), created.CheckoutSessionID)
	require.Equal(t, billing.CustomerID(cid), created.CustomerID)
	require.Nil(t, created.InvoiceID)
	require.Equal(t, catalog.Decimal("19.99"), created.Amount)
	require.Equal(t, catalog.Currency("USD"), created.Currency)
	require.Nil(t, created.OpenedAt)
	require.Nil(t, created.SubmittedAt)
	require.Equal(t, []billing.ProductID{billing.ProductID(prod1), billing.ProductID(prod2)}, created.ProductIDs)
	require.NotNil(t, created.Country)
	require.Equal(t, "FR", *created.Country)
	require.NotNil(t, created.Attribution)
	require.Equal(t, "newsletter", *created.Attribution.Source)
	require.Equal(t, "winter-2026", *created.Attribution.Campaign)
	require.True(t, created.Livemode)

	// Verify checkout.session.completed
	require.Equal(t, string(billing.HostEventCheckoutSessionCompleted), fakeDB.events[1].EventType)
	completed := decode(fakeDB.events[1])
	require.NotNil(t, completed.InvoiceID)
	require.Equal(t, billing.InvoiceID(invID), *completed.InvoiceID)
	require.NotNil(t, completed.OpenedAt)
	require.True(t, completed.OpenedAt.Equal(openedAt))
	require.NotNil(t, completed.SubmittedAt)
	require.True(t, completed.SubmittedAt.Equal(submittedAt))
	require.NotNil(t, completed.Country)
	require.Equal(t, "DE", *completed.Country, "billing country overrides IP country")
	require.False(t, completed.Livemode, "test charge PSP sets livemode=false")

	// Verify checkout.session.expired
	require.Equal(t, string(billing.HostEventCheckoutSessionExpired), fakeDB.events[2].EventType)
	expired := decode(fakeDB.events[2])
	require.Nil(t, expired.InvoiceID)
	require.NotNil(t, expired.OpenedAt)
	require.Nil(t, expired.SubmittedAt)
	require.Nil(t, expired.Country)
	require.Nil(t, expired.Attribution)
	require.True(t, expired.Livemode)
}
