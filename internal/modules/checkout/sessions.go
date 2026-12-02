// Package checkout owns frozen purchases before their invoice is issued.
package checkout

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const lifetime = 24 * time.Hour

var (
	ErrNotFound     = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Checkout session not found.")
	ErrNotExpirable = apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotExpirable, "The checkout session cannot be expired.")
	ErrNotPayable   = apperr.New(http.StatusConflict, billing.CodeCheckoutSessionNotPayable, "The checkout session takes no payment.")
)

// Service creates, freezes and reads purchases before they have an invoice.
type Service struct {
	database *db.DB
	invoices *invoices.Service
	clock    clockwork.Clock
	abandon  func(context.Context, uuid.UUID) error
}

func New(database *db.DB, invoices *invoices.Service, clock clockwork.Clock, abandon func(context.Context, uuid.UUID) error) *Service {
	return &Service{database: database, invoices: invoices, clock: clock, abandon: abandon}
}

// CreateInput is a prepared purchase. Keys and digests are bound at the
// request's authority seam.
type CreateInput struct {
	CustomerID    uuid.UUID
	Origin        billing.CheckoutSessionOrigin
	Lines         []billing.InvoiceLineParams
	FromCart      bool
	ExpectedTotal *int64
	CheckPayment  func(context.Context, *invoices.Quote) error
	Key           string
	Digest        []byte
	LinesDigest   []byte
	Facts         invoices.CheckoutFacts
	Attach        func(context.Context, *gen.Queries, gen.BillingCheckoutSession, bool, time.Time) error
}

// Session holds frozen checkout lines with their stored parent.
type Session struct {
	gen.BillingCheckoutSession
	Lines           []gen.BillingCheckoutSessionLine
	priceReferences map[uuid.UUID]billing.PriceID
}

// Preview prices the same lines as Create without taking any claims.
func (s *Service) Preview(ctx context.Context, customer uuid.UUID, lines []billing.InvoiceLineParams, digest []byte) (*invoices.Quote, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.database.Gen(ctx)
	var holder uuid.UUID
	if len(digest) != 0 {
		prior, err := q.GetOpenCheckoutSessionByLines(ctx, gen.GetOpenCheckoutSessionByLinesParams{
			MerchantID: mid.UUID(), CustomerID: customer, LinesDigest: digest,
		})
		switch {
		case err == nil:
			holder = prior.ID
		case !db.IsNotFound(err):
			return nil, err
		}
	}
	now := s.now()
	quote, err := s.invoices.Quote(ctx, q, mid.UUID(), customer, lines, holder, now)
	if err != nil || len(digest) == 0 || holder != uuid.Nil {
		return quote, err
	}
	prior, err := replaceableCheckout(ctx, q, mid.UUID(), customer, quote)
	if err != nil || prior == nil {
		return quote, err
	}
	return s.invoices.Quote(ctx, q, mid.UUID(), customer, lines, prior.ID, now)
}

// Create prices a purchase and reserves its ownership claims in one
// transaction. Retries return the original checkout.
func (s *Service) Create(ctx context.Context, in CreateInput) (*Session, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	if in.CustomerID == uuid.Nil || (in.Key == "") != (len(in.Digest) == 0) {
		return nil, false, apperr.Invalidf("a checkout requires a customer and a digest for its idempotency key")
	}
	merchantID := mid.UUID()
	var id uuid.UUID
	var found bool
	var expiredAttempt *uuid.UUID
	err = s.database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.database.NewWithPgxTx(tx).Gen(ctx)
		if err := db.EnsureCustomerRowQ(ctx, q, merchantID, in.CustomerID); err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: in.CustomerID}); err != nil {
			return err
		}
		now := s.now()
		attach := func(row gen.BillingCheckoutSession, replay bool) error {
			if in.Attach != nil {
				return in.Attach(ctx, q, row, replay, now)
			}
			return nil
		}
		if in.Key != "" {
			row, err := q.GetCheckoutSessionByKey(ctx, gen.GetCheckoutSessionByKeyParams{MerchantID: merchantID, IdempotencyKey: in.Key})
			switch {
			case err == nil && (row.CustomerID != in.CustomerID || row.Origin != string(in.Origin) || !bytes.Equal(row.RequestDigest, in.Digest)):
				return billing.ErrIdempotencyKeyReused
			case err == nil:
				id, found = row.ID, true
				return attach(row, true)
			case !db.IsNotFound(err):
				return err
			}
		}
		if len(in.LinesDigest) > 0 {
			prior, err := q.GetOpenCheckoutSessionByLines(ctx, gen.GetOpenCheckoutSessionByLinesParams{
				MerchantID: merchantID, CustomerID: in.CustomerID, LinesDigest: in.LinesDigest,
			})
			switch {
			case err == nil && (prior.ExpiresAt.After(now) || prior.PaymentStatus == string(billing.InvoicePaymentProcessing)):
				if in.ExpectedTotal != nil && *in.ExpectedTotal != prior.Total {
					return invoices.ErrTotalChanged
				}
				id, found = prior.ID, true
				return attach(prior, true)
			case err == nil:
				expiredAttempt, err = expire(ctx, q, prior, now)
				if err != nil {
					return err
				}
			case !db.IsNotFound(err):
				return err
			}
		}
		lines := in.Lines
		if in.FromCart {
			lines, err = s.invoices.TakeCart(ctx, q, merchantID, in.CustomerID)
			if err != nil {
				return err
			}
		}
		quote, err := s.invoices.Quote(ctx, q, merchantID, in.CustomerID, lines, uuid.Nil, now)
		if err != nil {
			return err
		}
		if in.Origin == billing.CheckoutSessionOriginCustomer && !in.FromCart {
			prior, err := replaceableCheckout(ctx, q, merchantID, in.CustomerID, quote)
			if err != nil {
				return err
			}
			if prior != nil {
				current, err := q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: merchantID, ID: prior.ID})
				if err != nil {
					return err
				}
				expiredAttempt, err = expire(ctx, q, current, now)
				if err != nil {
					return err
				}
				quote, err = s.invoices.Quote(ctx, q, merchantID, in.CustomerID, lines, uuid.Nil, now)
				if err != nil {
					return err
				}
			}
		}
		if i := quote.Refused(); i >= 0 {
			return &invoices.LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
		}
		if in.ExpectedTotal != nil && *in.ExpectedTotal != quote.Total {
			return invoices.ErrTotalChanged
		}
		unit := invoices.InMerchantUnit(quote.Currency)
		if in.CheckPayment != nil {
			if unit || quote.Total == 0 {
				return apperr.Invalidf("this checkout completes without a provider payment").WithParam("payment")
			}
			if err := in.CheckPayment(ctx, quote); err != nil {
				return err
			}
		}
		params := gen.CreateCheckoutSessionParams{
			MerchantID: merchantID, CustomerID: in.CustomerID, Origin: string(in.Origin), Currency: quote.Currency,
			Total: quote.Total, RequestDigest: in.Digest, LinesDigest: in.LinesDigest, Now: now, ExpiresAt: now.Add(lifetime),
		}
		if !unit {
			kind, number, err := invoices.CheckoutCustomerHistory(ctx, q, merchantID, in.CustomerID, now)
			if err != nil {
				return err
			}
			params.CustomerType, params.PurchaseNumber = &kind, &number
			params.IpCountry, params.Language = invoices.CheckoutRequestLocation(in.Facts)
			a := in.Facts.Attribution
			params.AttributionSource, params.AttributionMedium, params.AttributionCampaign = a.Source, a.Medium, a.Campaign
			params.AttributionTerm, params.AttributionContent, params.AttributionReferrer, params.AttributionAffiliate = a.Term, a.Content, a.Referrer, a.Affiliate
		}
		if in.Key != "" {
			params.IdempotencyKey = &in.Key
		}
		row, err := q.CreateCheckoutSession(ctx, params)
		if err != nil {
			return err
		}
		id = row.ID
		if err := storeLines(ctx, q, row, quote, now); err != nil {
			return err
		}
		if quote.Total == 0 || unit {
			if quote.Total > 0 && in.Key == "" {
				return apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "A checkout in a merchant's unit requires the Idempotency-Key header.")
			}
			_, err := s.complete(ctx, s.database.NewWithPgxTx(tx), row, nil, now)
			return err
		}
		return attach(row, false)
	})
	if err != nil {
		return nil, false, err
	}
	s.abandonAttempt(ctx, expiredAttempt)
	session, err := s.Get(ctx, billing.CheckoutSessionID(id), in.CustomerID)
	return session, found, err
}

// replaceableCheckout recognizes the buyer's own unpaid session for one
// unique product when they pick a different price.
func replaceableCheckout(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, quote *invoices.Quote) (*gen.BillingCheckoutSession, error) {
	if len(quote.Lines) != 1 {
		return nil, nil
	}
	line := quote.Lines[0]
	if line.Refusal == nil || line.Refusal.Code != invoices.RefusalAlreadyOwned || line.Refusal.OwnedBy == nil || line.Price == nil {
		return nil, nil
	}
	id, err := billing.ParseCheckoutSessionID(*line.Refusal.OwnedBy)
	if err != nil || id.IsZero() {
		return nil, nil
	}
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: merchantID, ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.CustomerID != customerID || row.Origin != string(billing.CheckoutSessionOriginCustomer) ||
		row.Status != string(billing.CheckoutSessionOpen) || row.PaymentStatus == string(billing.InvoicePaymentProcessing) {
		return nil, nil
	}
	prior, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: merchantID, CheckoutSessionID: row.ID})
	if err != nil || len(prior) != 1 || prior[0].PriceID == line.Price.ID {
		return nil, err
	}
	return &row, nil
}

func storeLines(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, quote *invoices.Quote, now time.Time) error {
	var keys []string
	for _, line := range quote.Lines {
		if line.ClaimKey != "" {
			keys = append(keys, line.ClaimKey)
		}
	}
	if len(keys) != 0 {
		if err := q.ReleaseLapsedPurchaseClaims(ctx, gen.ReleaseLapsedPurchaseClaimsParams{
			MerchantID: row.MerchantID, CustomerID: row.CustomerID, ClaimKeys: keys, IncludeLegacy: true, Now: now,
		}); err != nil {
			return err
		}
	}
	for i, line := range quote.Lines {
		p := gen.CreateCheckoutSessionLineParams{
			MerchantID: row.MerchantID, CheckoutSessionID: row.ID, Position: int32(i),
			PriceID: line.Price.ID, ProductID: line.Product.ID, Description: line.Product.DisplayName,
			UnitAmount: line.UnitAmount, Amount: line.Amount, Ownership: string(line.Ownership),
			ProviderAccessDefault: line.Price.ProviderAccessDefault,
		}
		if line.ClaimKey != "" {
			p.ClaimKey = &line.ClaimKey
		}
		for _, value := range []struct {
			from *int
			to   **int32
		}{
			{line.Quantity, &p.Quantity},
			{line.Price.RecurringCycleHours(), &p.BillingIntervalHours},
			{line.Price.BillingIntervalMonths, &p.BillingIntervalMonths},
			{line.Price.AccessDurationHours, &p.AccessDurationHours},
		} {
			var err error
			*value.to, err = invoices.LineInt32(value.from)
			if err != nil {
				return err
			}
		}
		if line.Credit != nil {
			var err error
			p.CreditGrant, err = json.Marshal(line.Credit)
			if err != nil {
				return err
			}
		}
		if err := q.CreateCheckoutSessionLine(ctx, p); err != nil {
			return err
		}
		if line.ClaimKey == "" {
			continue
		}
		n, err := q.ClaimCheckoutOwnership(ctx, gen.ClaimCheckoutOwnershipParams{
			MerchantID: row.MerchantID, CustomerID: row.CustomerID, ClaimKey: line.ClaimKey, CheckoutSessionID: row.ID, Now: now,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return &invoices.LineError{Index: i, Refusal: billing.InvoiceLineRefusal{
				Code: invoices.RefusalAlreadyOwned, Message: "The customer already holds the product.",
			}}
		}
	}
	return nil
}

// Get reads a checkout, applying the time limit before the expiry worker runs.
func (s *Service) Get(ctx context.Context, id billing.CheckoutSessionID, customer uuid.UUID) (*Session, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	q := s.database.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) || err == nil && customer != uuid.Nil && row.CustomerID != customer {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	lines, err := q.ListCheckoutSessionLines(ctx, gen.ListCheckoutSessionLinesParams{MerchantID: mid.UUID(), CheckoutSessionID: row.ID})
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		ids = append(ids, line.PriceID)
	}
	refs, err := db.PriceReferences(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	return &Session{BillingCheckoutSession: asOf(row, s.now()), Lines: lines, priceReferences: refs}, nil
}

func asOf(row gen.BillingCheckoutSession, now time.Time) gen.BillingCheckoutSession {
	if row.Status == string(billing.CheckoutSessionOpen) && row.PaymentStatus != string(billing.InvoicePaymentProcessing) && !row.ExpiresAt.After(now) {
		row.Status, row.PaymentStatus, row.ExpiredAt = string(billing.CheckoutSessionExpired), string(billing.InvoicePaymentRequiresPaymentMethod), &row.ExpiresAt
	}
	return row
}

// List returns a filtered, stable page of frozen checkout documents.
func (s *Service) List(ctx context.Context, filter billing.CheckoutSessionListParams, staff bool) (billing.ListPage[billing.CheckoutSession], error) {
	var page billing.ListPage[billing.CheckoutSession]
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	limit, err := pagination.Limit(filter.PageRequest)
	if err != nil {
		return page, err
	}
	at, after, err := pagination.After(filter.Cursor)
	if err != nil {
		return page, err
	}
	now, q := s.now(), s.database.Gen(ctx)
	params := gen.ListCheckoutSessionsParams{
		MerchantID: mid.UUID(), AfterCreatedAt: at, AfterID: after, Now: now, RowLimit: pagination.Fetch(limit),
	}
	if !filter.CustomerID.IsZero() {
		customer := filter.CustomerID.UUID()
		params.CustomerID = &customer
	}
	if filter.Status != "" {
		status := string(filter.Status)
		params.Status = &status
	}
	if filter.Origin != "" {
		origin := string(filter.Origin)
		params.Origin = &origin
	}
	rows, err := q.ListCheckoutSessions(ctx, params)
	if err != nil {
		return page, err
	}
	cut := pagination.Cut(rows, limit, func(row gen.BillingCheckoutSession) any {
		return pagination.TimeID{At: row.CreatedAt, ID: row.ID}
	})
	if len(cut.Items) == 0 {
		return page, nil
	}
	ids := make([]uuid.UUID, 0, len(cut.Items))
	for _, row := range cut.Items {
		ids = append(ids, row.ID)
	}
	lines, err := q.ListCheckoutSessionLinesByIDs(ctx, gen.ListCheckoutSessionLinesByIDsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return page, err
	}
	bySession := make(map[uuid.UUID][]gen.BillingCheckoutSessionLine, len(ids))
	priceIDs := make([]uuid.UUID, 0, len(lines))
	for _, line := range lines {
		priceIDs = append(priceIDs, line.PriceID)
		bySession[line.CheckoutSessionID] = append(bySession[line.CheckoutSessionID], line)
	}
	refs, err := db.PriceReferences(ctx, q, priceIDs)
	if err != nil {
		return page, err
	}
	page.Next = cut.Next
	for _, row := range cut.Items {
		s := Session{BillingCheckoutSession: asOf(row, now), Lines: bySession[row.ID], priceReferences: refs}
		view := s.View()
		if staff {
			view.Facts = s.Facts()
		}
		page.Items = append(page.Items, view)
	}
	return page, nil
}

func (s *Service) now() time.Time { return s.clock.Now().UTC().Truncate(time.Microsecond) }

func (s *Service) abandonAttempt(ctx context.Context, id *uuid.UUID) {
	if id == nil || s.abandon == nil {
		return
	}
	if err := s.abandon(ctx, *id); err != nil {
		s.database.Log.WarnContext(ctx, "collection verifier will close the expired checkout attempt", "attempt", *id, "error", err)
	}
}

// Expire closes an open purchase and releases its claims.
func (s *Service) Expire(ctx context.Context, id billing.CheckoutSessionID, customer uuid.UUID) (*Session, error) {
	if err := s.close(ctx, id.UUID(), customer, nil); err != nil {
		return nil, err
	}
	return s.Get(ctx, id, customer)
}

// ExpireIfDue persists the expiration projected by a read and abandons the
// provider attempt, then returns the latest state.
func (s *Service) ExpireIfDue(ctx context.Context, session *Session) (*Session, error) {
	if session.Status != string(billing.CheckoutSessionExpired) {
		return session, nil
	}
	now := s.now()
	if err := s.close(ctx, session.ID, session.CustomerID, &now); err != nil {
		return nil, err
	}
	return s.Get(ctx, billing.CheckoutSessionID(session.ID), session.CustomerID)
}

// ExpireDue closes due nonprocessing purchases with the same claim and attempt
// handling as customer and merchant expiry.
func (s *Service) ExpireDue(ctx context.Context, now time.Time, batch int32) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	for {
		ids, err := s.database.Gen(ctx).ListDueCheckoutSessions(ctx, gen.ListDueCheckoutSessionsParams{MerchantID: mid.UUID(), Now: now, RowLimit: batch})
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.close(ctx, id, uuid.Nil, &now); err != nil {
				return err
			}
		}
		if len(ids) < int(batch) {
			return nil
		}
	}
}

func (s *Service) close(ctx context.Context, id, customer uuid.UUID, due *time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	var abandoning *uuid.UUID
	err = s.database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.database.NewWithPgxTx(tx).Gen(ctx)
		row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
		if db.IsNotFound(err) || err == nil && customer != uuid.Nil && row.CustomerID != customer {
			if due != nil {
				return nil
			}
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: row.CustomerID}); err != nil {
			return err
		}
		row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: id})
		if err != nil {
			return err
		}
		if row.Status == string(billing.CheckoutSessionExpired) {
			return nil
		}
		if due != nil && (row.Status != string(billing.CheckoutSessionOpen) ||
			row.PaymentStatus == string(billing.InvoicePaymentProcessing) || row.ExpiresAt.After(*due)) {
			return nil
		}
		abandoning, err = expire(ctx, q, row, s.now())
		return err
	})
	if err == nil {
		s.abandonAttempt(ctx, abandoning)
	}
	return err
}

func expire(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, now time.Time) (*uuid.UUID, error) {
	n, err := q.ExpireCheckoutSession(ctx, gen.ExpireCheckoutSessionParams{MerchantID: row.MerchantID, ID: row.ID, Now: now})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrNotExpirable
	}
	if err := sessionEvent(ctx, q, row, billing.HostEventCheckoutExpired, nil, now); err != nil {
		return nil, err
	}
	if _, err := q.ReleaseCheckoutClaims(ctx, gen.ReleaseCheckoutClaimsParams{
		MerchantID: row.MerchantID, CustomerID: row.CustomerID, CheckoutSessionID: row.ID,
	}); err != nil {
		return nil, err
	}
	if row.AttemptID != nil {
		if _, err := q.SetCollectionAttemptStatus(ctx, gen.SetCollectionAttemptStatusParams{
			MerchantID: row.MerchantID, ID: *row.AttemptID, Status: "expired", Now: now,
		}); err != nil {
			return nil, err
		}
		if row.PaymentStatus == string(billing.InvoicePaymentRequiresAction) {
			return row.AttemptID, nil
		}
	}
	return nil, nil
}

// View builds the customer-facing checkout. A completion names its paid bill.
func (s *Session) View() billing.CheckoutSession {
	out := billing.CheckoutSession{
		ID: billing.CheckoutSessionID(s.ID), CustomerID: billing.CustomerID(s.CustomerID),
		Origin: billing.CheckoutSessionOrigin(s.Origin), Status: billing.CheckoutSessionStatus(s.Status),
		Currency: catalog.Currency(s.Currency), Total: s.Total,
		CreatedAt: s.CreatedAt, ExpiresAt: s.ExpiresAt, CompletedAt: s.CompletedAt, ExpiredAt: s.ExpiredAt,
		Payment:        billing.InvoicePayment{Status: billing.InvoicePaymentStatus(s.PaymentStatus)},
		PaymentOptions: []billing.InvoicePaymentOption{}, Lines: make([]billing.CheckoutSessionLine, 0, len(s.Lines)),
	}
	if len(s.PayUrlSecretHash) > 0 {
		out.SuccessURL, out.CancelURL = s.SuccessUrl, s.CancelUrl
		out.SavedPaymentMethods = s.SavedPaymentMethods != nil && *s.SavedPaymentMethods
		out.Embedded = s.Embedded != nil && *s.Embedded
	}
	if len(s.LastPaymentError) > 0 {
		var failure billing.PaymentFailure
		if json.Unmarshal(s.LastPaymentError, &failure) == nil {
			out.Payment.LastPaymentError = &failure
		}
	}
	if s.PaymentMethodID != nil {
		id := billing.PaymentMethodID(*s.PaymentMethodID)
		out.Payment.PaymentMethodID = &id
	}
	if s.PaymentID != nil {
		id := billing.PaymentID(*s.PaymentID)
		out.Payment.PaymentID = &id
	}
	if s.InvoiceID != nil {
		id := billing.InvoiceID(*s.InvoiceID)
		out.InvoiceID = &id
	}
	for _, line := range s.Lines {
		out.Lines = append(out.Lines, billing.CheckoutSessionLine{
			PriceID: s.priceReferences[line.PriceID], ProductID: billing.ProductID(line.ProductID),
			Description: line.Description, Quantity: asInt(line.Quantity), UnitAmount: line.UnitAmount, Amount: line.Amount,
			BillingIntervalHours: asInt(line.BillingIntervalHours), BillingIntervalMonths: asInt(line.BillingIntervalMonths),
			AccessDurationHours: asInt(line.AccessDurationHours),
		})
	}
	return out
}

func asInt(n *int32) *int {
	if n == nil {
		return nil
	}
	v := int(*n)
	return &v
}

// StillBuyable verifies the session's claims and entitlement conditions through
// the same purchase rules an invoice uses.
func (s *Service) StillBuyable(ctx context.Context, q *gen.Queries, session *Session, at time.Time) error {
	return s.invoices.CheckoutStillBuyable(ctx, q, session.BillingCheckoutSession, session.Lines, at)
}

// Declined closes the attempt and returns an open checkout to its pay form.
func (s *Service) Declined(ctx context.Context, d *db.DB, session, attempt uuid.UUID, failure *billing.PaymentFailure) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	q := d.Gen(ctx)
	row, err := q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: mid.UUID(), ID: session})
	if err != nil {
		return err
	}
	if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: row.CustomerID}); err != nil {
		return err
	}
	row, err = q.LockCheckoutSession(ctx, gen.LockCheckoutSessionParams{MerchantID: mid.UUID(), ID: session})
	if err != nil {
		return err
	}
	if _, err := q.SetCollectionAttemptStatus(ctx, gen.SetCollectionAttemptStatusParams{
		MerchantID: mid.UUID(), ID: attempt, Status: "failed", Now: now,
	}); err != nil {
		return err
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	n, err := q.SetCheckoutPaymentFailed(ctx, gen.SetCheckoutPaymentFailedParams{
		MerchantID: mid.UUID(), ID: session, AttemptID: attempt, LastPaymentError: raw, Now: now,
	})
	if err != nil || n == 0 || row.ExpiresAt.After(now) {
		return err
	}
	row.PaymentStatus = string(billing.InvoicePaymentRequiresPaymentMethod)
	_, err = expire(ctx, q, row, now)
	return err
}

// MarkSubmitted records when the customer tried to pay and fills missing
// request facts from that first submission.

func (s *Service) MarkSubmitted(ctx context.Context, customer billing.CustomerID, id billing.CheckoutSessionID, facts invoices.CheckoutFacts, country string, method uuid.UUID, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	params := gen.MarkCheckoutSessionSubmittedParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), ID: id.UUID(), Now: now}
	params.IpCountry, params.Language = invoices.CheckoutRequestLocation(facts)
	if country = invoices.Country(country); country != "" {
		params.BillingCountry = &country
	}
	if method != uuid.Nil {
		params.PaymentMethodID = &method
	}
	return s.database.Gen(ctx).MarkCheckoutSessionSubmitted(ctx, params)
}

// MarkOpened records the buyer's first authenticated view of an open checkout.
func (s *Service) MarkOpened(ctx context.Context, session *Session, facts invoices.CheckoutFacts) error {
	country, language := invoices.CheckoutRequestLocation(facts)
	return s.database.Gen(ctx).MarkCheckoutSessionOpened(ctx, gen.MarkCheckoutSessionOpenedParams{
		MerchantID: session.MerchantID, ID: session.ID, CustomerID: session.CustomerID,
		Now: s.now(), IpCountry: country, Language: language,
	})
}

// Facts reads the location and progress recorded for staff's checkout reports.
func (s *Session) Facts() *billing.InvoiceCheckout {
	if s.PurchaseNumber == nil || s.CustomerType == nil {
		return nil
	}
	out := &billing.InvoiceCheckout{CustomerType: billing.CustomerType(*s.CustomerType), PurchaseNumber: int(*s.PurchaseNumber),
		OpenedAt: s.OpenedAt, SubmittedAt: s.SubmittedAt, BillingCountry: s.BillingCountry, CardCountry: s.CardCountry,
		IPCountry: s.IpCountry, Language: s.Language,
		Attribution: billing.InvoiceAttribution{Source: s.AttributionSource, Medium: s.AttributionMedium, Campaign: s.AttributionCampaign,
			Term: s.AttributionTerm, Content: s.AttributionContent, Referrer: s.AttributionReferrer, Affiliate: s.AttributionAffiliate}}
	for _, evidence := range []struct {
		country *string
		source  billing.CountrySource
	}{{s.BillingCountry, billing.CountrySourceBillingAddress}, {s.CardCountry, billing.CountrySourceCard}, {s.IpCountry, billing.CountrySourceIP}} {
		if evidence.country != nil {
			country, source := *evidence.country, evidence.source
			out.Country, out.CountrySource = &country, &source
			break
		}
	}
	return out
}
