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
	Key           string
	Digest        []byte
	LinesDigest   []byte
	Attach        func(context.Context, *gen.Queries, gen.BillingCheckoutSession, bool, time.Time) error
}

// Session holds frozen checkout lines with their stored parent.
type Session struct {
	gen.BillingCheckoutSession
	Lines           []gen.BillingCheckoutSessionLine
	priceReferences map[uuid.UUID]billing.PriceID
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
			case err == nil && prior.ExpiresAt.After(now):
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
		if i := quote.Refused(); i >= 0 {
			return &invoices.LineError{Index: i, Refusal: *quote.Lines[i].Refusal}
		}
		if in.ExpectedTotal != nil && *in.ExpectedTotal != quote.Total {
			return invoices.ErrTotalChanged
		}
		params := gen.CreateCheckoutSessionParams{
			MerchantID: merchantID, CustomerID: in.CustomerID, Origin: string(in.Origin), Currency: quote.Currency,
			Total: quote.Total, RequestDigest: in.Digest, LinesDigest: in.LinesDigest, Now: now, ExpiresAt: now.Add(lifetime),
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
		if quote.Total == 0 || invoices.InMerchantUnit(quote.Currency) {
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

func storeLines(ctx context.Context, q *gen.Queries, row gen.BillingCheckoutSession, quote *invoices.Quote, now time.Time) error {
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
	if row.Status == string(billing.CheckoutSessionOpen) && row.PaymentStatus != string(billing.InvoicePaymentProcessing) && !row.ExpiresAt.After(s.now()) {
		row.Status, row.PaymentStatus, row.ExpiredAt = string(billing.CheckoutSessionExpired), string(billing.InvoicePaymentRequiresPaymentMethod), &row.ExpiresAt
	}
	return &Session{BillingCheckoutSession: row, Lines: lines, priceReferences: refs}, nil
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
	if _, err := q.SetCollectionAttemptStatus(ctx, gen.SetCollectionAttemptStatusParams{
		MerchantID: mid.UUID(), ID: attempt, Status: "failed", Now: now,
	}); err != nil {
		return err
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	_, err = q.SetCheckoutPaymentFailed(ctx, gen.SetCheckoutPaymentFailedParams{
		MerchantID: mid.UUID(), ID: session, AttemptID: attempt, LastPaymentError: raw, Now: now,
	})
	return err
}

// MarkSubmitted records when the customer tried to pay and fills missing
// request facts from that first submission.
func (s *Service) MarkSubmitted(ctx context.Context, customer billing.CustomerID, id billing.CheckoutSessionID, facts invoices.CheckoutFacts, now time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	params := gen.MarkCheckoutSessionSubmittedParams{MerchantID: mid.UUID(), CustomerID: customer.UUID(), ID: id.UUID(), Now: now}
	if facts.IPCountry != "" {
		params.IpCountry = &facts.IPCountry
	}
	if facts.Language != "" {
		params.Language = &facts.Language
	}
	return s.database.Gen(ctx).MarkCheckoutSessionSubmitted(ctx, params)
}
