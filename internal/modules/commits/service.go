// Package commits implements first-class prepaid credit commitments and
// postpaid minimum spend commitments (MARCs) layered directly onto scoped
// credit grants, invoices, and ASC 606 revenue recognition.
package commits

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/fulfil"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/timeutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

const (
	// LineSourceInstallment marks an invoice line billing one prepaid commit tranche.
	LineSourceInstallment = fulfil.LineSourceInstallment
	// LineSourceTrueup marks an invoice line billing a postpaid MARC shortfall.
	LineSourceTrueup = fulfil.LineSourceTrueup

	// MaxInstallments bounds the number of tranches in one commit schedule.
	MaxInstallments = 120
	// MaxNetTermsDays bounds net payment terms on commit invoices.
	MaxNetTermsDays = 3650
	// MaxRolloverDurationDays bounds rollover grant validity in days.
	MaxRolloverDurationDays = 3650
)

// Service manages prepaid and postpaid commits and their installment schedules.
type Service struct {
	db    *db.DB
	clock clockwork.Clock
}

// NewService constructs a commits Service.
func NewService(database *db.DB, clock clockwork.Clock) *Service {
	return &Service{
		db:    database,
		clock: timeutil.FirstClock(clock),
	}
}

func (s *Service) now() time.Time {
	return s.clock.Now().UTC().Truncate(time.Microsecond)
}

// CreateCommit creates a prepaid or postpaid commit with its installment
// schedule. Any installment whose due_at is at or before now is processed
// immediately inside the same transaction.
func (s *Service) CreateCommit(
	ctx context.Context,
	idempotencyKey string,
	params billing.CreateCommitParams,
) (*billing.Commit, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if len(idempotencyKey) > 512 {
		return nil, false, apperr.Invalidf("idempotency key must be at most 512 bytes").WithParam("Idempotency-Key")
	}
	reg, err := s.merchantRegistry(ctx)
	if err != nil {
		return nil, false, err
	}
	prep, err := prepareCommit(reg, params)
	if err != nil {
		return nil, false, err
	}
	var keyPtr *string
	var digest []byte
	if idempotencyKey != "" {
		keyPtr = &idempotencyKey
		digest, err = commitRequestDigest(prep)
		if err != nil {
			return nil, false, err
		}
	}

	now := s.now()
	var commitRow gen.BillingCommit
	var instRows []gen.BillingCommitInstallment
	var replayed bool

	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)

		if keyPtr != nil {
			existing, err := q.GetCommitByIdempotencyKey(ctx, gen.GetCommitByIdempotencyKeyParams{
				MerchantID:     mid.UUID(),
				IdempotencyKey: *keyPtr,
			})
			if err == nil {
				if !bytes.Equal(existing.RequestDigest, digest) {
					return billing.ErrIdempotencyKeyReused
				}
				loaded, err := q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
					MerchantID: mid.UUID(),
					CommitIds:  []uuid.UUID{existing.ID},
				})
				if err != nil {
					return err
				}
				commitRow, instRows, replayed = existing, loaded, true
				return nil
			}
			if !db.IsNotFound(err) {
				return err
			}
		}

		// Take unit scale lock before customer lock if a merchant unit is used.
		if prep.creditCurrency != nil && currency.IsUnitCode(*prep.creditCurrency) {
			book := ledger.NewBook(q, mid.UUID(), func() time.Time { return now })
			if _, err := book.UnitScale(ctx, *prep.creditCurrency); err != nil {
				return apperr.Invalidf("%v", err).WithParam("credit_currency")
			}
		}

		if _, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: prep.customerID}); err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer not found").WithParam("customer_id")
			}
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: prep.customerID}); err != nil {
			return err
		}

		// Re-check idempotency under customer lock.
		if keyPtr != nil {
			existing, err := q.GetCommitByIdempotencyKey(ctx, gen.GetCommitByIdempotencyKeyParams{
				MerchantID:     mid.UUID(),
				IdempotencyKey: *keyPtr,
			})
			if err == nil {
				if !bytes.Equal(existing.RequestDigest, digest) {
					return billing.ErrIdempotencyKeyReused
				}
				loaded, err := q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
					MerchantID: mid.UUID(),
					CommitIds:  []uuid.UUID{existing.ID},
				})
				if err != nil {
					return err
				}
				commitRow, instRows, replayed = existing, loaded, true
				return nil
			}
			if !db.IsNotFound(err) {
				return err
			}
		}

		if err := verifyCommitScopeEntities(ctx, q, mid.UUID(), prep.scope); err != nil {
			return err
		}

		commitID := uuidutil.NewV7()
		var grantOn *string
		if prep.grantOn != "" {
			v := string(prep.grantOn)
			grantOn = &v
		}
		var grantPrio *int16
		if prep.grantPriority != nil {
			v := int16(*prep.grantPriority) // #nosec G115 -- validated 0..255
			grantPrio = &v
		}
		var rolloverDays *int32
		if prep.rolloverDurationDays != nil {
			v := int32(*prep.rolloverDurationDays) // #nosec G115 -- validated 1..MaxRolloverDurationDays
			rolloverDays = &v
		}

		created, err := q.CreateCommit(ctx, gen.CreateCommitParams{
			MerchantID:           mid.UUID(),
			ID:                   commitID,
			CustomerID:           prep.customerID,
			Kind:                 string(prep.kind),
			Status:               string(billing.CommitStatusScheduled),
			Currency:             prep.currency,
			CreditCurrency:       prep.creditCurrency,
			TotalAmount:          prep.totalAmount,
			CreditAmount:         prep.creditAmount,
			GrantOn:              grantOn,
			GrantPriority:        grantPrio,
			RolloverCap:          prep.rolloverCap,
			RolloverDurationDays: rolloverDays,
			ApplicableProductIds: prep.scope.ProductIDs,
			ApplicableMeterKeys:  prep.scope.MeterKeys,
			ApplicableOrigins:    originsToStrings(prep.scope.Origins),
			CollectionMethod:     string(prep.collectionMethod),
			NetTermsDays:         int32(prep.netTermsDays), // #nosec G115 -- validated 0..MaxNetTermsDays
			StartsAt:             prep.startsAt,
			EndsAt:               prep.endsAt,
			Memo:                 prep.memo,
			IdempotencyKey:       keyPtr,
			RequestDigest:        digest,
			Now:                  now,
		})
		if err != nil {
			if db.IsUniqueViolation(err) && keyPtr != nil {
				return billing.ErrIdempotencyKeyReused
			}
			return err
		}

		createdInsts := make([]gen.BillingCommitInstallment, 0, len(prep.installments))
		for idx, tr := range prep.installments {
			var trRollDays *int32
			if tr.RolloverDurationDays != nil {
				v := int32(*tr.RolloverDurationDays) // #nosec G115 -- validated 1..MaxRolloverDurationDays
				trRollDays = &v
			}
			inst, err := q.CreateCommitInstallment(ctx, gen.CreateCommitInstallmentParams{
				MerchantID:           mid.UUID(),
				ID:                   uuidutil.NewV7(),
				CommitID:             commitID,
				CustomerID:           prep.customerID,
				Sequence:             int32(idx + 1), // #nosec G115 -- at most MaxInstallments
				PeriodStartsAt:       tr.PeriodStartsAt,
				PeriodEndsAt:         tr.PeriodEndsAt,
				DueAt:                tr.DueAt,
				InvoiceAmount:        tr.InvoiceAmount,
				CreditAmount:         tr.CreditAmount,
				GrantExpiresAt:       tr.GrantExpiresAt,
				RolloverCap:          tr.RolloverCap,
				RolloverDurationDays: trRollDays,
				Status:               string(billing.CommitInstallmentScheduled),
				Now:                  now,
			})
			if err != nil {
				return err
			}
			createdInsts = append(createdInsts, inst)
		}

		if err := recordCommitEvent(ctx, q, billing.HostEventCommitCreated, created, nil, now, "commit.created:"+created.ID.String()); err != nil {
			return err
		}

		// Process any tranche already due (typically installment 1 when starts_at <= now).
		for _, inst := range createdInsts {
			if !inst.DueAt.After(now) {
				if err := processDueInstallmentLocked(ctx, d, mid.UUID(), inst.ID, now, s.clock); err != nil {
					return err
				}
			}
		}

		commitRow, err = q.GetCommit(ctx, gen.GetCommitParams{MerchantID: mid.UUID(), ID: commitID})
		if err != nil {
			return err
		}
		instRows, err = q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
			MerchantID: mid.UUID(),
			CommitIds:  []uuid.UUID{commitID},
		})
		return err
	})
	if err != nil {
		return nil, false, err
	}
	view, err := commitView(reg, commitRow, instRows)
	if err != nil {
		return nil, false, err
	}
	return view, replayed, nil
}

// GetCommit reads one commit with its ordered installment tranches.
func (s *Service) GetCommit(ctx context.Context, id billing.CommitID) (*billing.Commit, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("id is required").WithParam("id")
	}
	q := s.db.ReadGen(ctx)
	row, err := q.GetCommit(ctx, gen.GetCommitParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if db.IsNotFound(err) {
		return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "commit not found").WithParam("id")
	}
	if err != nil {
		return nil, err
	}
	insts, err := q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
		MerchantID: mid.UUID(),
		CommitIds:  []uuid.UUID{row.ID},
	})
	if err != nil {
		return nil, err
	}
	reg, err := s.registryForRows(ctx, []gen.BillingCommit{row})
	if err != nil {
		return nil, err
	}
	return commitView(reg, row, insts)
}

// ListCommits pages the merchant's commits, newest first.
func (s *Service) ListCommits(ctx context.Context, params billing.CommitListParams) (billing.ListPage[billing.Commit], error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[billing.Commit]{}, err
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return billing.ListPage[billing.Commit]{}, err
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return billing.ListPage[billing.Commit]{}, err
	}
	var custID *uuid.UUID
	if !params.CustomerID.IsZero() {
		id := params.CustomerID.UUID()
		custID = &id
	}
	var kind *string
	if params.Kind != "" {
		if params.Kind != billing.CommitKindPrepaid && params.Kind != billing.CommitKindPostpaid {
			return billing.ListPage[billing.Commit]{}, apperr.Invalidf("kind must be prepaid or postpaid").WithParam("kind")
		}
		k := string(params.Kind)
		kind = &k
	}
	var status *string
	if params.Status != "" {
		switch params.Status {
		case billing.CommitStatusScheduled, billing.CommitStatusActive, billing.CommitStatusCompleted, billing.CommitStatusCanceled:
			st := string(params.Status)
			status = &st
		default:
			return billing.ListPage[billing.Commit]{}, apperr.Invalidf("invalid commit status %q", params.Status).WithParam("status")
		}
	}
	q := s.db.ReadGen(ctx)
	rows, err := q.ListCommits(ctx, gen.ListCommitsParams{
		MerchantID: mid.UUID(),
		CustomerID: custID,
		Kind:       kind,
		Status:     status,
		AfterAt:    afterAt,
		AfterID:    afterID,
		RowLimit:   pagination.Fetch(limit),
	})
	if err != nil {
		return billing.ListPage[billing.Commit]{}, err
	}
	cut := pagination.Cut(rows, limit, func(r gen.BillingCommit) any {
		return pagination.TimeID{At: r.CreatedAt, ID: r.ID}
	})
	ids := make([]uuid.UUID, len(cut.Items))
	for i, r := range cut.Items {
		ids[i] = r.ID
	}
	byCommit := make(map[uuid.UUID][]gen.BillingCommitInstallment, len(ids))
	if len(ids) > 0 {
		instRows, err := q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
			MerchantID: mid.UUID(),
			CommitIds:  ids,
		})
		if err != nil {
			return billing.ListPage[billing.Commit]{}, err
		}
		for _, inst := range instRows {
			byCommit[inst.CommitID] = append(byCommit[inst.CommitID], inst)
		}
	}
	reg, err := s.registryForRows(ctx, cut.Items)
	if err != nil {
		return billing.ListPage[billing.Commit]{}, err
	}
	items := make([]billing.Commit, 0, len(cut.Items))
	for _, r := range cut.Items {
		v, err := commitView(reg, r, byCommit[r.ID])
		if err != nil {
			return billing.ListPage[billing.Commit]{}, err
		}
		items = append(items, *v)
	}
	return billing.ListPage[billing.Commit]{Items: items, HasMore: cut.HasMore, Next: cut.Next}, nil
}

// CancelCommit cancels future scheduled installments of a commit while keeping
// already issued invoices and minted grants intact.
func (s *Service) CancelCommit(ctx context.Context, id billing.CommitID, params billing.CancelCommitParams) (*billing.Commit, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsZero() {
		return nil, apperr.Invalidf("id is required").WithParam("id")
	}
	reason, err := sanitizeOptionalText(params.Reason, "reason", 1024)
	if err != nil {
		return nil, err
	}
	now := s.now()
	var commitRow gen.BillingCommit
	var instRows []gen.BillingCommitInstallment
	err = s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := s.db.NewWithPgxTx(tx).Gen(ctx)
		head, err := q.GetCommit(ctx, gen.GetCommitParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "commit not found").WithParam("id")
		}
		if err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: head.CustomerID}); err != nil {
			return err
		}
		locked, err := q.GetCommitForUpdate(ctx, gen.GetCommitForUpdateParams{MerchantID: mid.UUID(), ID: id.UUID()})
		if db.IsNotFound(err) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "commit not found").WithParam("id")
		}
		if err != nil {
			return err
		}
		if locked.Status == string(billing.CommitStatusCompleted) || locked.Status == string(billing.CommitStatusCanceled) {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, fmt.Sprintf("commit is already %s", locked.Status)).WithParam("id")
		}
		if _, err := q.CancelScheduledCommitInstallments(ctx, gen.CancelScheduledCommitInstallmentsParams{
			MerchantID: mid.UUID(),
			CommitID:   locked.ID,
			Now:        now,
		}); err != nil {
			return err
		}
		canceled, err := q.CancelCommitRow(ctx, gen.CancelCommitRowParams{
			MerchantID:   mid.UUID(),
			ID:           locked.ID,
			CancelReason: reason,
			Now:          now,
		})
		if err != nil {
			return err
		}
		if err := recordCommitEvent(ctx, q, billing.HostEventCommitCanceled, canceled, nil, now, "commit.canceled:"+canceled.ID.String()); err != nil {
			return err
		}
		commitRow = canceled
		instRows, err = q.ListCommitInstallmentsByCommitIDs(ctx, gen.ListCommitInstallmentsByCommitIDsParams{
			MerchantID: mid.UUID(),
			CommitIds:  []uuid.UUID{canceled.ID},
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	reg, err := s.registryForRows(ctx, []gen.BillingCommit{commitRow})
	if err != nil {
		return nil, err
	}
	return commitView(reg, commitRow, instRows)
}

// ProcessDueInstallment executes one scheduled commit installment (prepaid
// invoicing/granting or postpaid MARC shortfall evaluation) in a transaction
// under the customer's spend lock.
func (s *Service) ProcessDueInstallment(ctx context.Context, merchantID, installmentID uuid.UUID) error {
	now := s.now()
	return s.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		inst, err := q.GetCommitInstallmentForUpdate(ctx, gen.GetCommitInstallmentForUpdateParams{
			MerchantID: merchantID,
			ID:         installmentID,
		})
		if db.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if inst.Status != string(billing.CommitInstallmentScheduled) || inst.DueAt.After(now) {
			return nil
		}
		// Acquire customer spend lock before modifying balances or invoices.
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: inst.CustomerID}); err != nil {
			return err
		}
		return processDueInstallmentLocked(ctx, d, merchantID, installmentID, now, s.clock)
	})
}

func (s *Service) merchantRegistry(ctx context.Context) (currency.Registry, error) {
	if s.db == nil || s.db.MerchantConfig() == nil {
		return currency.Registry{}, nil
	}
	return merchantconfig.NewStore(s.db).Registry(ctx)
}

func (s *Service) registryForRows(ctx context.Context, rows []gen.BillingCommit) (currency.Registry, error) {
	for _, r := range rows {
		if r.CreditCurrency != nil && currency.IsUnitCode(*r.CreditCurrency) {
			return s.merchantRegistry(ctx)
		}
	}
	return currency.Registry{}, nil
}

type preparedCommit struct {
	customerID           uuid.UUID
	kind                 billing.CommitKind
	currency             string
	creditCurrency       *string
	totalAmount          int64
	creditAmount         *int64
	grantOn              billing.CommitGrantOn
	grantPriority        *int
	rolloverCap          *int64
	rolloverDurationDays *int
	scope                ledger.GrantScope
	collectionMethod     billing.InvoiceCollectionMethod
	netTermsDays         int
	startsAt             time.Time
	endsAt               time.Time
	memo                 *string
	installments         []InstallmentPlan
}

func prepareCommit(reg currency.Registry, params billing.CreateCommitParams) (preparedCommit, error) {
	if params.CustomerID.IsZero() {
		return preparedCommit{}, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if params.Kind != billing.CommitKindPrepaid && params.Kind != billing.CommitKindPostpaid {
		return preparedCommit{}, apperr.Invalidf("kind must be prepaid or postpaid").WithParam("kind")
	}
	cur := moneyutil.NormalizeCurrency(string(params.Currency))
	if cur == "" {
		return preparedCommit{}, apperr.Invalidf("currency is required").WithParam("currency")
	}
	if currency.IsUnitCode(cur) {
		return preparedCommit{}, apperr.Invalidf("commit billing currency must be a monetary currency, not a merchant unit").WithParam("currency")
	}
	if _, ok := currency.Lookup(cur); !ok {
		return preparedCommit{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, fmt.Sprintf("unsupported currency %q", cur)).WithParam("currency")
	}
	totalAmount, err := moneyutil.ParseWire(reg, cur, params.TotalAmount)
	if err != nil || totalAmount <= 0 {
		return preparedCommit{}, apperr.Invalidf("total_amount must be a positive %s amount", cur).WithParam("total_amount")
	}

	method := params.CollectionMethod
	if method == "" {
		method = billing.CollectSendInvoice
	}
	switch method {
	case billing.CollectSendInvoice:
	case billing.CollectChargeAutomatically:
		if err := moneyutil.RequireFiatCurrency(cur); err != nil {
			return preparedCommit{}, apperr.Invalidf("charge_automatically requires a fiat currency").WithParam("collection_method")
		}
	default:
		return preparedCommit{}, apperr.Invalidf("collection_method must be send_invoice or charge_automatically").WithParam("collection_method")
	}

	netTerms := 0
	if params.NetTermsDays != nil {
		if *params.NetTermsDays < 0 || *params.NetTermsDays > MaxNetTermsDays {
			return preparedCommit{}, apperr.Invalidf("net_terms_days must be between 0 and %d", MaxNetTermsDays).WithParam("net_terms_days")
		}
		netTerms = *params.NetTermsDays
	}

	if params.StartsAt.IsZero() || params.EndsAt.IsZero() {
		return preparedCommit{}, apperr.Invalidf("starts_at and ends_at are required").WithParam("starts_at")
	}
	startsAt := params.StartsAt.UTC().Truncate(time.Microsecond)
	endsAt := params.EndsAt.UTC().Truncate(time.Microsecond)
	if !endsAt.After(startsAt) {
		return preparedCommit{}, apperr.Invalidf("ends_at must be strictly after starts_at").WithParam("ends_at")
	}

	memo, err := sanitizeOptionalText(params.Memo, "memo", 2000)
	if err != nil {
		return preparedCommit{}, err
	}

	rawScope := ledger.GrantScope{
		ProductIDs: make([]uuid.UUID, len(params.ApplicableProductIDs)),
		MeterKeys:  slices.Clone(params.ApplicableMeterKeys),
		Origins:    slices.Clone(params.ApplicableOrigins),
	}
	for i, pid := range params.ApplicableProductIDs {
		rawScope.ProductIDs[i] = pid.UUID()
	}
	if err := ledger.ValidateGrantScope(rawScope); err != nil {
		return preparedCommit{}, apperr.Invalidf("%v", err)
	}
	scope := ledger.CanonicalizeGrantScope(rawScope)

	prep := preparedCommit{
		customerID:       params.CustomerID.UUID(),
		kind:             params.Kind,
		currency:         cur,
		totalAmount:      totalAmount,
		scope:            scope,
		collectionMethod: method,
		netTermsDays:     netTerms,
		startsAt:         startsAt,
		endsAt:           endsAt,
		memo:             memo,
	}

	if params.Kind == billing.CommitKindPrepaid {
		creditCur := cur
		if params.CreditCurrency != nil && strings.TrimSpace(string(*params.CreditCurrency)) != "" {
			creditCur = moneyutil.NormalizeCurrency(string(*params.CreditCurrency))
			if err := moneyutil.ValidateBalanceCurrency(creditCur); err != nil {
				return preparedCommit{}, apperr.Invalidf("%v", err).WithParam("credit_currency")
			}
			if !currency.IsUnitCode(creditCur) && creditCur != cur {
				return preparedCommit{}, apperr.Invalidf("credit_currency %q must match billing currency %q or be a merchant pricing unit", creditCur, cur).WithParam("credit_currency")
			}
			if _, ok := reg.Lookup(creditCur); !ok {
				return preparedCommit{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, fmt.Sprintf("unsupported credit_currency %q", creditCur)).WithParam("credit_currency")
			}
		}
		prep.creditCurrency = &creditCur

		var creditAmt int64
		if params.CreditAmount == nil {
			if creditCur != cur {
				return preparedCommit{}, apperr.Invalidf("credit_amount is required when credit_currency differs from currency").WithParam("credit_amount")
			}
			creditAmt = totalAmount
		} else {
			creditAmt, err = moneyutil.ParseWire(reg, creditCur, *params.CreditAmount)
			if err != nil || creditAmt <= 0 {
				return preparedCommit{}, apperr.Invalidf("credit_amount must be a positive %s amount", creditCur).WithParam("credit_amount")
			}
		}
		prep.creditAmount = &creditAmt

		grantOn := params.GrantOn
		if grantOn == "" {
			grantOn = billing.CommitGrantOnPaid
		}
		if grantOn != billing.CommitGrantOnPaid && grantOn != billing.CommitGrantOnInvoiced {
			return preparedCommit{}, apperr.Invalidf("grant_on must be paid or invoiced").WithParam("grant_on")
		}
		prep.grantOn = grantOn

		prio := ledger.PaidPriority
		if params.GrantPriority != nil {
			if *params.GrantPriority < 0 || *params.GrantPriority > ledger.MaxPriority {
				return preparedCommit{}, apperr.Invalidf("grant_priority must be between 0 and %d", ledger.MaxPriority).WithParam("grant_priority")
			}
			prio = *params.GrantPriority
		}
		prep.grantPriority = &prio

		rollCap, rollDays, err := parseRolloverPolicy(reg, creditCur, params.RolloverCap, params.RolloverDurationDays)
		if err != nil {
			return preparedCommit{}, err
		}
		prep.rolloverCap = rollCap
		prep.rolloverDurationDays = rollDays
	} else {
		if params.CreditCurrency != nil && strings.TrimSpace(string(*params.CreditCurrency)) != "" {
			return preparedCommit{}, apperr.Invalidf("credit_currency is only allowed on prepaid commits").WithParam("credit_currency")
		}
		if params.CreditAmount != nil {
			return preparedCommit{}, apperr.Invalidf("credit_amount is only allowed on prepaid commits").WithParam("credit_amount")
		}
		if params.GrantOn != "" {
			return preparedCommit{}, apperr.Invalidf("grant_on is only allowed on prepaid commits").WithParam("grant_on")
		}
		if params.GrantPriority != nil {
			return preparedCommit{}, apperr.Invalidf("grant_priority is only allowed on prepaid commits").WithParam("grant_priority")
		}
		if params.RolloverCap != nil || params.RolloverDurationDays != nil {
			return preparedCommit{}, apperr.Invalidf("rollover settings are only allowed on prepaid commits").WithParam("rollover_cap")
		}
	}

	if len(params.Installments) > 0 {
		if params.InstallmentCount > 0 && params.InstallmentCount != len(params.Installments) {
			return preparedCommit{}, apperr.Invalidf("installment_count must match installments length").WithParam("installment_count")
		}
		plans, err := buildExplicitSchedule(reg, prep, params.Installments)
		if err != nil {
			return preparedCommit{}, err
		}
		prep.installments = plans
	} else {
		count := params.InstallmentCount
		if count == 0 {
			count = 1
		}
		plans, err := SplitSchedule(ScheduleSpec{
			Kind:                 prep.kind,
			StartsAt:             prep.startsAt,
			EndsAt:               prep.endsAt,
			TotalAmount:          prep.totalAmount,
			CreditAmount:         prep.creditAmount,
			RolloverCap:          prep.rolloverCap,
			RolloverDurationDays: prep.rolloverDurationDays,
			Count:                count,
		})
		if err != nil {
			return preparedCommit{}, err
		}
		prep.installments = plans
	}

	if method == billing.CollectChargeAutomatically {
		for i, tr := range prep.installments {
			if _, err := moneyutil.NativeToRailMinorExact(cur, tr.InvoiceAmount); err != nil {
				return preparedCommit{}, apperr.Invalidf("installment %d invoice_amount must be whole minor units for charge_automatically", i+1).WithParam("installments")
			}
		}
	}

	return prep, nil
}

func parseRolloverPolicy(reg currency.Registry, creditCur string, capDec *catalog.Decimal, durDays *int) (*int64, *int, error) {
	var rollCap *int64
	if capDec != nil {
		v, err := moneyutil.ParseWire(reg, creditCur, *capDec)
		if err != nil || v < 0 {
			return nil, nil, apperr.Invalidf("rollover_cap must be a non-negative %s amount", creditCur).WithParam("rollover_cap")
		}
		rollCap = &v
	}
	hasCap := rollCap != nil && *rollCap > 0
	if hasCap {
		if durDays == nil || *durDays <= 0 || *durDays > MaxRolloverDurationDays {
			return nil, nil, apperr.Invalidf("rollover_duration_days must be between 1 and %d when rollover_cap > 0", MaxRolloverDurationDays).WithParam("rollover_duration_days")
		}
		d := *durDays
		return rollCap, &d, nil
	}
	if durDays != nil {
		return nil, nil, apperr.Invalidf("rollover_duration_days requires rollover_cap > 0").WithParam("rollover_duration_days")
	}
	return rollCap, nil, nil
}

func verifyCommitScopeEntities(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, scope ledger.GrantScope) error {
	if len(scope.ProductIDs) > 0 {
		rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{
			MerchantID: merchantID,
			Ids:        scope.ProductIDs,
		})
		if err != nil {
			return err
		}
		if len(rows) != len(scope.ProductIDs) {
			return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "one or more applicable_product_ids were not found").WithParam("applicable_product_ids")
		}
	}
	for _, key := range scope.MeterKeys {
		if _, err := q.GetUsageMeterWithCatalog(ctx, gen.GetUsageMeterWithCatalogParams{MerchantID: merchantID, MeterKey: key}); err != nil {
			if db.IsNotFound(err) {
				return apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, fmt.Sprintf("meter %q not found", key)).WithParam("applicable_meter_keys")
			}
			return err
		}
	}
	return nil
}

func sanitizeOptionalText(in *string, param string, maxBytes int) (*string, error) {
	if in == nil {
		return nil, nil
	}
	raw := *in
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, apperr.Invalidf("%s must be valid UTF-8 without NUL bytes", param).WithParam(param)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed) > maxBytes {
		return nil, apperr.Invalidf("%s must be at most %d bytes", param, maxBytes).WithParam(param)
	}
	return &trimmed, nil
}

func commitRequestDigest(prep preparedCommit) ([]byte, error) {
	raw, err := json.Marshal(struct {
		CustomerID           uuid.UUID                       `json:"customer_id"`
		Kind                 billing.CommitKind              `json:"kind"`
		Currency             string                          `json:"currency"`
		CreditCurrency       *string                         `json:"credit_currency"`
		TotalAmount          int64                           `json:"total_amount"`
		CreditAmount         *int64                          `json:"credit_amount"`
		GrantOn              billing.CommitGrantOn           `json:"grant_on"`
		GrantPriority        *int                            `json:"grant_priority"`
		RolloverCap          *int64                          `json:"rollover_cap"`
		RolloverDurationDays *int                            `json:"rollover_duration_days"`
		ProductIDs           []uuid.UUID                     `json:"applicable_product_ids"`
		MeterKeys            []string                        `json:"applicable_meter_keys"`
		Origins              []billing.InvoiceOrigin         `json:"applicable_origins"`
		CollectionMethod     billing.InvoiceCollectionMethod `json:"collection_method"`
		NetTermsDays         int                             `json:"net_terms_days"`
		StartsAt             time.Time                       `json:"starts_at"`
		EndsAt               time.Time                       `json:"ends_at"`
		Memo                 *string                         `json:"memo"`
		Installments         []InstallmentPlan               `json:"installments"`
	}{
		CustomerID:           prep.customerID,
		Kind:                 prep.kind,
		Currency:             prep.currency,
		CreditCurrency:       prep.creditCurrency,
		TotalAmount:          prep.totalAmount,
		CreditAmount:         prep.creditAmount,
		GrantOn:              prep.grantOn,
		GrantPriority:        prep.grantPriority,
		RolloverCap:          prep.rolloverCap,
		RolloverDurationDays: prep.rolloverDurationDays,
		ProductIDs:           prep.scope.ProductIDs,
		MeterKeys:            prep.scope.MeterKeys,
		Origins:              prep.scope.Origins,
		CollectionMethod:     prep.collectionMethod,
		NetTermsDays:         prep.netTermsDays,
		StartsAt:             prep.startsAt,
		EndsAt:               prep.endsAt,
		Memo:                 prep.memo,
		Installments:         prep.installments,
	})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

func originsToStrings(origins []billing.InvoiceOrigin) []string {
	if len(origins) == 0 {
		return nil
	}
	out := make([]string, len(origins))
	for i, o := range origins {
		out[i] = string(o)
	}
	return out
}

func originsFromStrings(raw []string) []billing.InvoiceOrigin {
	if len(raw) == 0 {
		return nil
	}
	out := make([]billing.InvoiceOrigin, len(raw))
	for i, s := range raw {
		out[i] = billing.InvoiceOrigin(s)
	}
	return out
}

func commitView(reg currency.Registry, row gen.BillingCommit, insts []gen.BillingCommitInstallment) (*billing.Commit, error) {
	money := moneyutil.Wire{Reg: reg}
	out := &billing.Commit{
		ID:               billing.CommitID(row.ID),
		CustomerID:       billing.CustomerID(row.CustomerID),
		Kind:             billing.CommitKind(row.Kind),
		Status:           billing.CommitStatus(row.Status),
		Currency:         catalog.Currency(row.Currency),
		TotalAmount:      money.Amount(row.TotalAmount, row.Currency),
		CollectionMethod: billing.InvoiceCollectionMethod(row.CollectionMethod),
		NetTermsDays:     int(row.NetTermsDays),
		StartsAt:         row.StartsAt.UTC(),
		EndsAt:           row.EndsAt.UTC(),
		CanceledAt:       row.CanceledAt,
		CancelReason:     row.CancelReason,
		Memo:             row.Memo,
		Installments:     make([]billing.CommitInstallment, 0, len(insts)),
		CreatedAt:        row.CreatedAt.UTC(),
		UpdatedAt:        row.UpdatedAt.UTC(),
	}
	creditCur := row.Currency
	if row.CreditCurrency != nil {
		cc := catalog.Currency(*row.CreditCurrency)
		out.CreditCurrency = &cc
		creditCur = *row.CreditCurrency
	}
	if row.CreditAmount != nil {
		d := money.Amount(*row.CreditAmount, creditCur)
		out.CreditAmount = &d
	}
	if row.GrantOn != nil {
		g := billing.CommitGrantOn(*row.GrantOn)
		out.GrantOn = &g
	}
	if row.GrantPriority != nil {
		p := int(*row.GrantPriority)
		out.GrantPriority = &p
	}
	if row.RolloverCap != nil {
		d := money.Amount(*row.RolloverCap, creditCur)
		out.RolloverCap = &d
	}
	if row.RolloverDurationDays != nil {
		d := int(*row.RolloverDurationDays)
		out.RolloverDurationDays = &d
	}
	if len(row.ApplicableProductIds) > 0 {
		out.ApplicableProductIDs = make([]billing.ProductID, len(row.ApplicableProductIds))
		for i, id := range row.ApplicableProductIds {
			out.ApplicableProductIDs[i] = billing.ProductID(id)
		}
	}
	if len(row.ApplicableMeterKeys) > 0 {
		out.ApplicableMeterKeys = slices.Clone(row.ApplicableMeterKeys)
	}
	if len(row.ApplicableOrigins) > 0 {
		out.ApplicableOrigins = originsFromStrings(row.ApplicableOrigins)
	}
	for _, inst := range insts {
		item := billing.CommitInstallment{
			ID:             billing.CommitInstallmentID(inst.ID),
			CommitID:       billing.CommitID(inst.CommitID),
			Sequence:       int(inst.Sequence),
			PeriodStartsAt: inst.PeriodStartsAt.UTC(),
			PeriodEndsAt:   inst.PeriodEndsAt.UTC(),
			DueAt:          inst.DueAt.UTC(),
			InvoiceAmount:  money.Amount(inst.InvoiceAmount, row.Currency),
			GrantExpiresAt: inst.GrantExpiresAt,
			Status:         billing.CommitInstallmentStatus(inst.Status),
			ProcessedAt:    inst.ProcessedAt,
			CreatedAt:      inst.CreatedAt.UTC(),
			UpdatedAt:      inst.UpdatedAt.UTC(),
		}
		if inst.CreditAmount != nil {
			d := money.Amount(*inst.CreditAmount, creditCur)
			item.CreditAmount = &d
		}
		if inst.RolloverCap != nil {
			d := money.Amount(*inst.RolloverCap, creditCur)
			item.RolloverCap = &d
		}
		if inst.RolloverDurationDays != nil {
			d := int(*inst.RolloverDurationDays)
			item.RolloverDurationDays = &d
		}
		if inst.InvoiceID != nil {
			id := billing.InvoiceID(*inst.InvoiceID)
			item.InvoiceID = &id
		}
		if inst.CreditGrantID != nil {
			id := billing.CreditGrantID(*inst.CreditGrantID)
			item.CreditGrantID = &id
		}
		if inst.RolloverGrantID != nil {
			id := billing.CreditGrantID(*inst.RolloverGrantID)
			item.RolloverGrantID = &id
		}
		if inst.QualifiedSpend != nil {
			d := money.Amount(*inst.QualifiedSpend, row.Currency)
			item.QualifiedSpend = &d
		}
		if inst.ShortfallAmount != nil {
			d := money.Amount(*inst.ShortfallAmount, row.Currency)
			item.ShortfallAmount = &d
		}
		out.Installments = append(out.Installments, item)
	}
	return out, money.Err
}

func recordCommitEvent(
	ctx context.Context,
	q *gen.Queries,
	kind billing.HostEventType,
	commit gen.BillingCommit,
	inst *gen.BillingCommitInstallment,
	at time.Time,
	dedupeKey string,
) error {
	payload := hostevents.Commit{
		CommitID:     billing.CommitID(commit.ID),
		CustomerID:   billing.CustomerID(commit.CustomerID),
		Kind:         billing.CommitKind(commit.Kind),
		Status:       billing.CommitStatus(commit.Status),
		Currency:     catalog.Currency(commit.Currency),
		TotalAmount:  commit.TotalAmount,
		CancelReason: commit.CancelReason,
	}
	var amount *int64
	cur := commit.Currency
	if inst != nil {
		id := billing.CommitInstallmentID(inst.ID)
		payload.InstallmentID = &id
		if inst.InvoiceID != nil {
			invID := billing.InvoiceID(*inst.InvoiceID)
			payload.InvoiceID = &invID
		}
		if inst.CreditGrantID != nil {
			cgID := billing.CreditGrantID(*inst.CreditGrantID)
			payload.CreditGrantID = &cgID
		}
		invAmt := inst.InvoiceAmount
		payload.InvoiceAmount = &invAmt
		payload.QualifiedSpend = inst.QualifiedSpend
		payload.ShortfallAmount = inst.ShortfallAmount
		if inst.ShortfallAmount != nil {
			v := *inst.ShortfallAmount
			amount = &v
		} else {
			v := inst.InvoiceAmount
			amount = &v
		}
	} else {
		v := commit.TotalAmount
		amount = &v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID:  commit.MerchantID,
		EventType:   string(kind),
		SubjectType: "commit",
		SubjectID:   commit.ID,
		Amount:      amount,
		Currency:    &cur,
		OccurredAt:  at.UTC(),
		Data:        raw,
		DedupeKey:   dedupeKey,
	})
}
