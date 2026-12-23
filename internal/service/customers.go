package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/erasure"
	directory "github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ErrCustomerNotFound is a customer the merchant never declared or billed.
var ErrCustomerNotFound = apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "customer not found").WithParam("customer")

// errDirectoryUnavailable is a read the merchant's directory could not answer.
var errDirectoryUnavailable = apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "The customer directory is unavailable.")

// customers builds the customer objects of rows, in order: their contacts in
// one directory lookup, and each billing section in one read for every row.
func (s *Service) customers(ctx context.Context, mid billing.MerchantID, rows []gen.BillingCustomer) ([]billing.Customer, error) {
	return s.customersWith(ctx, s.rt.DB.Gen(ctx), mid, rows)
}

func (s *Service) customersWith(ctx context.Context, q *gen.Queries, mid billing.MerchantID, rows []gen.BillingCustomer) ([]billing.Customer, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	var found map[uuid.UUID]directory.Contact
	if s.rt.Contacts != nil && len(ids) > 0 {
		var err error
		if found, err = s.rt.Contacts.Contacts(ctx, mid, ids); err != nil {
			s.Log.WarnContext(ctx, "customer contacts unavailable", logx.Err(err))
			return nil, errDirectoryUnavailable
		}
	}
	merchantSettings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, err
	}
	settings, err := customerSettings(ctx, q, mid.UUID(), ids, merchantSettings)
	if err != nil {
		return nil, err
	}
	money, err := s.ledgerService().CustomersMoney(ctx, ids)
	if err != nil {
		return nil, err
	}
	summaries, err := customerPaymentSummaries(ctx, q, mid.UUID(), ids)
	if err != nil {
		return nil, err
	}
	out := make([]billing.Customer, len(rows))
	for i, row := range rows {
		m := money[row.ID]
		if err := s.withUnits(ctx, m.Wallets); err != nil {
			return nil, err
		}
		out[i] = billing.Customer{
			ID: billing.CustomerID(row.ID), Key: row.Key, CreatedAt: row.CreatedAt,
			Settings: settings[row.ID], CreditBalances: m.Wallets,
			DefaultPaymentMethodID: (*billing.PaymentMethodID)(row.DefaultPaymentMethodID),
			DefaultAddressID:       (*billing.AddressID)(row.DefaultAddressID),
			PaymentSummaries:       summaries[row.ID],
			TaxAddress:             tax.ParseStoredAddress(row.TaxAddress),
			TaxID:                  tax.TaxIDFromCustomer(row.TaxIDType, row.TaxIDValue),
			TaxExempt:              billing.TaxExempt(row.TaxExempt),
		}
		if contact, ok := found[row.ID]; ok {
			out[i].Contact = contact.Customer()
		}
	}
	return out, nil
}

func customerPaymentSummaries(ctx context.Context, q *gen.Queries, mid uuid.UUID, ids []uuid.UUID) (map[uuid.UUID][]billing.CustomerPaymentSummary, error) {
	out := make(map[uuid.UUID][]billing.CustomerPaymentSummary, len(ids))
	for _, id := range ids {
		out[id] = []billing.CustomerPaymentSummary{}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.ListCustomerPaymentSummaries(ctx, gen.ListCustomerPaymentSummariesParams{MerchantID: mid, CustomerIds: ids})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		var firstPaidAt *time.Time
		if r.HasFirstPaid {
			t := r.FirstPaidAt.UTC()
			firstPaidAt = &t
		}
		paid, err := moneyutil.FormatMoney(r.NetPaidAmount, r.Currency)
		if err != nil {
			return nil, err
		}
		out[r.CustomerID] = append(out[r.CustomerID], billing.CustomerPaymentSummary{
			Currency:      catalog.Currency(r.Currency),
			NetPaidAmount: paid,
			FirstPaidAt:   firstPaidAt,
		})
	}
	return out, nil
}

// GetCustomer reads one customer: its contact, its settings, its default card,
// and per currency its balance and payment summary.
func (s *Service) GetCustomer(ctx context.Context, id billing.CustomerID) (*billing.Customer, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	row, err := s.rt.DB.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: id.UUID()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrCustomerNotFound
	}
	if err != nil {
		return nil, err
	}
	out, err := s.customers(ctx, mid, []gen.BillingCustomer{row})
	if err != nil {
		return nil, err
	}
	return &out[0], nil
}

// CustomerByRef is the customer a reference names, its id or the merchant's
// key for it: a UUID is an id, anything else a key. A key no customer holds is
// ErrCustomerNotFound; an id is not looked up.
func (s *Service) CustomerByRef(ctx context.Context, ref string) (billing.CustomerID, error) {
	id, key, err := customerkey.Ref(ref)
	if err != nil {
		return id, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, err.Error()).WithParam("customer_id")
	}
	if key == "" {
		return id, nil
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return id, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return id, err
	}
	found, err := customerkey.Resolve(ctx, s.rt.DB.Gen(ctx), mid.UUID(), []string{key})
	if err != nil {
		return id, err
	}
	id, ok := found[key]
	if !ok {
		return id, ErrCustomerNotFound.WithParam("customer_id")
	}
	return id, nil
}

// ListCustomers lists the merchant's customers, identified first and then
// newest first, or those a search finds. Members keeps those holding access now.
func (s *Service) ListCustomers(ctx context.Context, params billing.CustomerListParams) (billing.ListPage[billing.Customer], error) {
	var page billing.ListPage[billing.Customer]
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return page, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return page, err
	}
	q := s.rt.DB.ReadGen(ctx)
	if params.IDs != nil {
		rows, err := q.ListCustomersByIDs(ctx, gen.ListCustomersByIDsParams{MerchantID: mid.UUID(), Ids: uuidutil.Of(params.IDs)})
		if err != nil {
			return page, err
		}
		page.Items, err = s.customersWith(ctx, q, mid, rows)
		return page, err
	}
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return page, err
	}
	if search := strings.TrimSpace(params.Search); search != "" {
		var eligible directory.CustomerFilter
		if params.Members {
			policy, err := entitlements.LoadDunningAccessPolicy(ctx, s.rt.DB)
			if err != nil {
				return page, err
			}
			at := s.now()
			eligible = func(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
				members, err := q.ListMemberCustomerIDs(ctx, gen.ListMemberCustomerIDsParams{
					MerchantID:           mid.UUID(),
					Ids:                  ids,
					At:                   at,
					SuspendDuringDunning: policy.SuspendDuringDunning,
					SuspendWhenHeld:      policy.SuspendWhenHeld,
				})
				if err != nil {
					return nil, err
				}
				allowed := make(map[uuid.UUID]bool, len(members))
				for _, id := range members {
					allowed[id] = true
				}
				return allowed, nil
			}
		}
		ids, err := s.searchCustomers(ctx, mid, search, limit, eligible)
		if err != nil {
			return page, err
		}
		rows, err := q.ListCustomersByIDs(ctx, gen.ListCustomersByIDsParams{MerchantID: mid.UUID(), Ids: ids})
		if err != nil {
			return page, err
		}
		// Preserve search rank through hydration.
		rank := make(map[uuid.UUID]int, len(ids))
		for i, id := range ids {
			rank[id] = i
		}
		slices.SortStableFunc(rows, func(a, b gen.BillingCustomer) int { return rank[a.ID] - rank[b.ID] })
		page.Items, err = s.customersWith(ctx, q, mid, rows)
		return page, err
	}
	type customerCursor struct {
		pagination.TimeID
		Identified *bool `json:"r"`
	}
	var after customerCursor
	present, err := pagination.Decode(params.Cursor, &after)
	if err != nil {
		return page, err
	}
	var afterAt *time.Time
	var afterID *uuid.UUID
	if present {
		if after.At.IsZero() || after.ID == uuid.Nil || after.Identified == nil {
			return page, pagination.ErrInvalidCursor
		}
		afterAt, afterID = &after.At, &after.ID
	}
	var rows []gen.ListCustomersRow
	if params.Members {
		policy, err := entitlements.LoadDunningAccessPolicy(ctx, s.rt.DB)
		if err != nil {
			return page, err
		}
		members, err := q.ListMemberCustomers(ctx, gen.ListMemberCustomersParams{
			MerchantID:           mid.UUID(),
			AfterAt:              afterAt,
			AfterID:              afterID,
			AfterIdentified:      after.Identified,
			At:                   s.now(),
			SuspendDuringDunning: policy.SuspendDuringDunning,
			SuspendWhenHeld:      policy.SuspendWhenHeld,
			RowLimit:             pagination.Fetch(limit),
		})
		if err != nil {
			return page, err
		}
		rows = make([]gen.ListCustomersRow, len(members))
		for i, member := range members {
			rows[i] = gen.ListCustomersRow{
				BillingCustomer: gen.BillingCustomer{
					ID: member.ID, MerchantID: member.MerchantID, Issuer: member.Issuer, Key: member.Key,
					CreatedAt: member.CreatedAt, SignedInAt: member.SignedInAt,
					InvoiceNetTermsDays: member.InvoiceNetTermsDays, InvoiceCollectionMethod: member.InvoiceCollectionMethod,
					InvoicePoNumber: member.InvoicePoNumber, InvoiceTax: member.InvoiceTax,
					InvoiceBillingContacts: member.InvoiceBillingContacts, InvoiceMemo: member.InvoiceMemo,
					LowBalanceAmounts: member.LowBalanceAmounts, DefaultPaymentMethodID: member.DefaultPaymentMethodID,
					CollectionRevokedAt: member.CollectionRevokedAt, UsageSuspendedAt: member.UsageSuspendedAt,
					UsageSuspensionReason: member.UsageSuspensionReason, TaxAddress: member.TaxAddress,
					TaxIDType: member.TaxIDType, TaxIDValue: member.TaxIDValue, TaxExempt: member.TaxExempt,
					DefaultAddressID: member.DefaultAddressID, Limits: member.Limits, ErasedAt: member.ErasedAt,
				},
				Identified: member.Identified,
			}
		}
	} else {
		rows, err = q.ListCustomers(ctx, gen.ListCustomersParams{
			MerchantID: mid.UUID(), AfterAt: afterAt, AfterID: afterID,
			AfterIdentified: after.Identified, RowLimit: pagination.Fetch(limit),
		})
		if err != nil {
			return page, err
		}
	}
	cut := pagination.Cut(rows, limit, func(c gen.ListCustomersRow) any {
		return customerCursor{
			TimeID:     pagination.TimeID{At: c.BillingCustomer.CreatedAt, ID: c.BillingCustomer.ID},
			Identified: &c.Identified,
		}
	})
	page.HasMore = cut.HasMore
	page.Next = cut.Next
	customers := make([]gen.BillingCustomer, len(cut.Items))
	for i, row := range cut.Items {
		customers[i] = row.BillingCustomer
	}
	page.Items, err = s.customersWith(ctx, q, mid, customers)
	return page, err
}

// searchCustomers is the ids a search names, in its order: the customer
// whose id it is, else the newest whose id begins with it, then those whose
// contact the directory finds.
func (s *Service) searchCustomers(ctx context.Context, mid billing.MerchantID, search string, limit int, eligible directory.CustomerFilter) ([]uuid.UUID, error) {
	ids, err := s.searchCustomerIDs(ctx, mid, search, limit, eligible)
	if errors.Is(err, directory.ErrSearchTooBroad) {
		return nil, narrowCustomerSearch()
	}
	if err != nil || len(ids) == limit || s.rt.Contacts == nil {
		return ids, err
	}
	contactFilter := eligible
	if len(ids) > 0 {
		contactFilter = func(ctx context.Context, candidates []uuid.UUID) (map[uuid.UUID]bool, error) {
			var allowed map[uuid.UUID]bool
			if eligible != nil {
				var err error
				allowed, err = eligible(ctx, candidates)
				if err != nil {
					return nil, err
				}
			} else {
				allowed = make(map[uuid.UUID]bool, len(candidates))
				for _, id := range candidates {
					allowed[id] = true
				}
			}
			for _, id := range ids {
				delete(allowed, id)
			}
			return allowed, nil
		}
	}
	found, err := s.rt.Contacts.SearchCustomers(ctx, mid, search, limit-len(ids), contactFilter)
	if errors.Is(err, directory.ErrSearchTooBroad) {
		return nil, narrowCustomerSearch()
	}
	if err != nil {
		s.Log.WarnContext(ctx, "customer search unavailable", logx.Err(err))
		return nil, errDirectoryUnavailable
	}
	for _, c := range found {
		ids = append(ids, c.CustomerID)
	}
	return ids, nil
}

func narrowCustomerSearch() error {
	return apperr.Invalidf("narrow the search by entering more of the email, username, or customer ID").WithParam("search")
}

// searchCustomerIDs consumes ID matches in rank order until the result is
// full or the bounded prefix scan is exhausted.
func (s *Service) searchCustomerIDs(ctx context.Context, mid billing.MerchantID, search string, limit int, eligible directory.CustomerFilter) ([]uuid.UUID, error) {
	id, exactErr := uuid.Parse(search)
	lo, hi, prefix := idPrefix(search)
	if exactErr != nil && !prefix {
		return nil, nil
	}
	if exactErr == nil {
		lo, hi = id, id
	}
	const batchSize, scanLimit = 500, 5000
	q := s.rt.DB.ReadGen(ctx)
	params := gen.ListCustomersByIDRangeParams{MerchantID: mid.UUID(), Lo: lo, Hi: hi}
	var ids []uuid.UUID
	batch := limit
	for offset := 0; ; {
		n := max(1, min(batch, scanLimit-offset))
		params.RowLimit = int32(n)       // #nosec G115 -- a page limit or batchSize
		params.RowOffset = int32(offset) // #nosec G115 -- bounded by scanLimit
		rows, err := q.ListCustomersByIDRange(ctx, params)
		if err != nil {
			return nil, err
		}
		if offset+len(rows) > scanLimit {
			return nil, directory.ErrSearchTooBroad
		}
		var allowed map[uuid.UUID]bool
		if eligible != nil && len(rows) > 0 {
			candidates := make([]uuid.UUID, len(rows))
			for i, row := range rows {
				candidates[i] = row.ID
			}
			allowed, err = eligible(ctx, candidates)
			if err != nil {
				return nil, err
			}
		}
		for _, row := range rows {
			if eligible == nil || allowed[row.ID] {
				ids = append(ids, row.ID)
			}
		}
		if len(ids) >= limit || len(rows) < n {
			return ids[:min(len(ids), limit)], nil
		}
		offset += n
		batch = batchSize
	}
}

// minIDPrefix is the fewest hex digits an id search reads as an id's start.
const minIDPrefix = 4

// idPrefix is the range of ids that begin with search: minIDPrefix to 31 hex
// digits, dashes ignored.
func idPrefix(search string) (lo, hi uuid.UUID, ok bool) {
	digits := strings.ToLower(strings.ReplaceAll(search, "-", ""))
	if len(digits) < minIDPrefix || len(digits) >= 32 || strings.Trim(digits, "0123456789abcdef") != "" {
		return uuid.UUID{}, uuid.UUID{}, false
	}
	lo, errLo := uuid.Parse(digits + strings.Repeat("0", 32-len(digits)))
	hi, errHi := uuid.Parse(digits + strings.Repeat("f", 32-len(digits)))
	return lo, hi, errLo == nil && errHi == nil
}

// GetCustomerAccount is the customer's own summary. A customer never billed
// has no money yet: empty lists, not a refusal. Its own read issues what its
// credit allowances owe first.
func (s *Service) GetCustomerAccount(ctx context.Context, customer billing.CustomerID) (*billing.CustomerAccount, error) {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := s.issueWalletCredit(ctx, customer, ""); err != nil {
		return nil, err
	}
	money, err := s.ledgerService().CustomersMoney(ctx, []uuid.UUID{customer.UUID()})
	if err != nil {
		return nil, err
	}
	m := money[customer.UUID()]
	if err := s.withUnits(ctx, m.Wallets); err != nil {
		return nil, err
	}
	currencies := make([]string, 0, len(m.Wallets))
	for _, b := range m.Wallets {
		currencies = append(currencies, string(b.Currency))
	}
	lines, err := s.ledgerService().LowBalanceLines(ctx, customer, currencies)
	if err != nil {
		return nil, err
	}
	card, err := s.collector().DefaultPaymentMethod(ctx, customer)
	if err != nil {
		return nil, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	defaultAddr, err := s.rt.DB.Gen(ctx).GetCustomerDefaultAddressID(ctx, gen.GetCustomerDefaultAddressIDParams{MerchantID: mid.UUID(), CustomerID: customer.UUID()})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	return &billing.CustomerAccount{
		ID:                     billing.CustomerID(customer),
		CreditBalances:         m.Wallets,
		DefaultPaymentMethodID: (*billing.PaymentMethodID)(card),
		DefaultAddressID:       (*billing.AddressID)(defaultAddr),
		LowBalanceLines:        lines,
	}, nil
}

// CreateCustomer makes one customer OpenRails has not billed yet and returns
// its customer record.
func (s *Service) CreateCustomer(ctx context.Context, params billing.CreateCustomerParams) (*billing.Customer, error) {
	if params.CustomerID.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	if err := s.EnsureCustomers(ctx, []billing.CustomerID{params.CustomerID}); err != nil {
		return nil, err
	}
	return s.GetCustomer(ctx, params.CustomerID)
}

// EnsureCustomers makes the customers ids names that OpenRails has not
// billed yet; ensuring one again changes nothing.
func (s *Service) EnsureCustomers(ctx context.Context, ids []billing.CustomerID) error {
	if len(ids) == 0 {
		return apperr.Invalidf("customer_ids must name 1 to %d customers", billing.MaxBatchItems).WithParam("customer_ids")
	}
	ids, err := pagination.IDs("customer_ids", ids)
	if err != nil {
		return err
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	return s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return db.EnsureCustomerRowsQ(ctx, gen.New(tx), mid.UUID(), uuidutil.Of(ids))
	})
}

// DeleteCustomer is the customer's account deletion: access ends now on
// every subscription (live ones are canceled as an account deletion, ones
// canceled before lose their paid period), then its personal data is
// erased. Its billing records stay. Every cancel is checked and admitted
// together before any runs; a refusal changes nothing, and one a race lets
// through leaves the rest for a retry, which converges: retry until it
// succeeds. With verified emails, erasure also covers unmatched imports for
// a customer the merchant has no record of.
func (s *Service) DeleteCustomer(ctx context.Context, id billing.CustomerID, params billing.DeleteCustomerParams) (*billing.CustomerErasureResult, error) {
	if id.IsZero() {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidCustomerID, "").WithParam("customer_id")
	}
	admin, err := s.adminSubscriptions()
	if err != nil || s.rt.DestructiveAdmissions == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "account deletion is unavailable")
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	const reason = "account deleted"
	now := s.now()
	var ending []*models.Subscription
	var commands []destructive.Command
	for page := (billing.PageRequest{Limit: billing.MaxPageLimit}); ; {
		subs, err := admin.ListSubscriptions(ctx, subscriptions.GetSubscriptionsFilters{CustomerID: id}, page)
		if err != nil {
			return nil, err
		}
		for _, row := range subs.Items {
			sub := row.Subscription
			paid := (sub.Status == models.StatusEnded && subscriptionEndedAt(sub).After(now)) ||
				(sub.CancelAtPeriodEnd && sub.CurrentPeriodEndsAt != nil && sub.CurrentPeriodEndsAt.After(now))
			if !sub.Status.Live() && !paid {
				continue
			}
			if err := admin.CheckCancel(ctx, sub, true); err != nil {
				return nil, err
			}
			command, err := subscriptions.CancellationCommand(ctx, sub, reason, true, true, false)
			if err != nil {
				return nil, err
			}
			ending, commands = append(ending, sub), append(commands, command)
		}
		if subs.Next == "" {
			break
		}
		page.Cursor = subs.Next
	}
	if len(commands) > 0 {
		actions, err := s.rt.DestructiveAdmissions.AdmitBatch(ctx, commands)
		if err != nil {
			return nil, err
		}
		ctx = destructive.BindPreparedActions(ctx, actions)
	}
	for _, sub := range ending {
		if err := admin.CancelSubscription(ctx, sub, reason, true, true); err != nil {
			return nil, err
		}
	}
	result, err := erasure.Eraser{
		DB:         s.rt.DB,
		Admissions: s.rt.DestructiveAdmissions,
		Contacts:   s.rt.Contacts,
		Clock:      s.rt.Clock,
	}.Customer(ctx, mid, id.UUID(), params.Emails)
	switch {
	case errors.Is(err, destructive.ErrDrainsBusy):
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the erasure drains are busy; retry later")
	case errors.Is(err, erasure.ErrDirectory):
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "the customer directory did not answer; retry the erasure before deleting the user")
	}
	return result, err
}

func subscriptionEndedAt(sub *models.Subscription) time.Time {
	if sub.EndedAt != nil {
		return sub.EndedAt.UTC()
	}
	if sub.CurrentPeriodEndsAt != nil {
		return sub.CurrentPeriodEndsAt.UTC()
	}
	return time.Time{}
}
