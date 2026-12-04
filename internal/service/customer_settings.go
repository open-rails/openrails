package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/mail"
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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// maxTrustLevelBytes bounds a stored trust level.
const maxTrustLevelBytes = 64

// ErrCustomerKeyTaken is a key another customer of the merchant holds.
var ErrCustomerKeyTaken = apperr.New(http.StatusConflict, billing.CodeCustomerKeyTaken, "another customer of the merchant holds the key").WithParam("key")

// UpdateCustomer changes one customer's key and settings and returns them.
// The change is validated whole before anything is written; a customer
// OpenRails has not seen is created.
func (s *Service) UpdateCustomer(ctx context.Context, customer billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	if customer.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	change, err := validateCustomerSettings(customer.UUID(), params)
	if err != nil {
		return nil, err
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
	if len(change.creditLimits) > 0 || len(change.usageBilling) > 0 || len(change.trustLevels) > 0 || change.setPolicy {
		unlock, err := s.rt.DB.LockUsagePolicy(ctx, mid)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	if change.policy != nil {
		settings, err := merchantconfig.NewStore(s.rt.DB).Settings(ctx)
		if err != nil {
			return nil, err
		}
		if _, ok := settings.Policies[*change.policy]; !ok {
			return nil, ErrBillingPolicyNotFound.WithParam("billing_policy")
		}
	}
	if change.setProfile {
		// Read before the transaction: only these currencies' usage invoices
		// are ever charged automatically.
		if change.termed, err = s.ledgerService().UsageTermCurrencies(ctx); err != nil {
			return nil, err
		}
	}
	out := billing.CustomerSettingsResult{ID: billing.CustomerID(customer)}
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		// A customer is the host's subject: one OpenRails has not billed yet
		// is created, as every commerce write does.
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), change.customer); err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: change.customer, MerchantID: mid.UUID()}); err != nil {
			return err
		}
		now := s.rt.Clock.Now()
		apply := func() error { return change.apply(ctx, q, mid.UUID(), now) }
		if len(change.trustLevels) > 0 || change.setPolicy {
			// The customer's delinquency policy follows its billing policy.
			settle := apply
			apply = func() error {
				return delinquency.CustomerChange(ctx, s.rt.DB.NewWithPgxTx(tx), change.customer, now, settle)
			}
		}
		if err := apply(); err != nil {
			return err
		}
		if len(change.creditLimits) > 0 || len(change.usageBilling) > 0 || len(change.trustLevels) > 0 || change.setPolicy {
			accounts, err := q.ListReceivablesByCustomer(ctx, gen.ListReceivablesByCustomerParams{MerchantID: mid.UUID(), CustomerID: change.customer})
			if err != nil {
				return err
			}
			for _, account := range accounts {
				if err := s.ledgerService().ValidateUsageBillingAccountTx(ctx, q, change.customer, account.Currency); err != nil {
					return apperr.Invalidf("%s", err).WithParam("usage_billing")
				}
				if err := s.ledgerService().WithDatabase(s.rt.DB.NewWithPgxTx(tx)).WakeUsageBillingTx(ctx, q, change.customer, account.Currency); err != nil {
					return err
				}
			}
		}
		settings, err := customerSettings(ctx, q, mid.UUID(), []uuid.UUID{change.customer})
		if err != nil {
			return err
		}
		out.Settings = settings[change.customer]
		row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: change.customer})
		out.Key = row.Key
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// SetLowBalanceLine sets the customer's own low-balance line in a currency
// (a null amount inherits the merchant's) and answers the effective line. The
// low notice is re-armed.
func (s *Service) SetLowBalanceLine(ctx context.Context, customer billing.CustomerID, currency string, params billing.SetLowBalanceLineParams) (*billing.EffectiveLowBalanceLine, error) {
	if customer.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	currency, err := settingsCurrency(currency, "currency", map[string]bool{})
	if err != nil {
		return nil, err
	}
	line := billing.LowBalanceLine{Currency: catalog.Currency(currency), Amount: params.Amount}
	if err := ledger.ValidateLowBalanceLine(line, ""); err != nil {
		return nil, err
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
	err = s.rt.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := db.EnsureCustomerRowQ(ctx, q, mid.UUID(), customer.UUID()); err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{ID: customer.UUID(), MerchantID: mid.UUID()}); err != nil {
			return err
		}
		return ledger.SetLowBalanceLinesTx(ctx, q, mid.UUID(), customer.UUID(), []billing.LowBalanceLine{line})
	})
	if err != nil {
		return nil, err
	}
	lines, err := s.ledgerService().LowBalanceLines(ctx, customer, []string{currency})
	if err != nil {
		return nil, err
	}
	return &lines[0], nil
}

// customerSettingsChange is one validated, canonical change.
type customerSettingsChange struct {
	customer        uuid.UUID
	setKey          bool
	key             *string
	creditLimits    []billing.CreditLimit
	trustLevels     []billing.TrustLevel
	lowBalanceLines []billing.LowBalanceLine
	amountDueLines  []billing.AmountDueLine
	setPolicy       bool
	policy          *string
	setProfile      bool
	invoiceProfile  *ledger.CustomerInvoiceProfile
	usageBilling    []billing.UsageBillingAccountUpdate
	// termed are the currencies the merchant's usage terms cover.
	termed []string
}

func validateCustomerSettings(customer uuid.UUID, params billing.UpdateCustomerParams) (customerSettingsChange, error) {
	c := customerSettingsChange{customer: customer}
	if params.Key.Set {
		c.setKey = true
		if !params.Key.Null {
			if err := customerkey.Check(params.Key.Value); err != nil {
				return c, apperr.Invalidf("%s", err).WithParam("key")
			}
			c.key = &params.Key.Value
		}
	}
	usageCurrencies := map[string]bool{}
	for i, account := range params.UsageBilling {
		field := fmt.Sprintf("usage_billing[%d]", i)
		currency, err := settingsCurrency(string(account.Currency), field+".currency", usageCurrencies)
		if err != nil {
			return c, err
		}
		account.Currency = catalog.Currency(currency)
		if account.BillingAnchor.Set && !account.BillingAnchor.Null {
			if account.BillingAnchor.Value.IsZero() {
				return c, apperr.Invalidf("billing_anchor must be a timestamp").WithParam(field + ".billing_anchor")
			}
			account.BillingAnchor.Value = account.BillingAnchor.Value.UTC()
		}
		if account.MinimumInvoiceAmount.Set && !account.MinimumInvoiceAmount.Null && account.MinimumInvoiceAmount.Value < 0 {
			return c, apperr.Invalidf("minimum_invoice_amount must be nonnegative").WithParam(field + ".minimum_invoice_amount")
		}
		c.usageBilling = append(c.usageBilling, account)
	}
	currencies := map[string]bool{}
	for j, limit := range params.CreditLimits {
		field := fmt.Sprintf("credit_limits[%d]", j)
		currency, err := settingsCurrency(string(limit.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		if limit.Inherit && limit.Amount != 0 {
			return c, apperr.Invalidf("inherit requires amount zero").WithParam(field + ".amount")
		}
		if limit.Amount < 0 {
			return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
		}
		c.creditLimits = append(c.creditLimits, billing.CreditLimit{Currency: catalog.Currency(currency), Amount: limit.Amount, Inherit: limit.Inherit})
	}
	currencies = map[string]bool{}
	for j, level := range params.TrustLevels {
		field := fmt.Sprintf("trust_levels[%d]", j)
		currency, err := settingsCurrency(string(level.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		name := strings.TrimSpace(level.TrustLevel)
		if len(name) > maxTrustLevelBytes {
			return c, apperr.Invalidf("trust_level exceeds %d bytes", maxTrustLevelBytes).WithParam(field + ".trust_level")
		}
		c.trustLevels = append(c.trustLevels, billing.TrustLevel{Currency: catalog.Currency(currency), TrustLevel: name})
	}
	currencies = map[string]bool{}
	for j, line := range params.LowBalanceLines {
		field := fmt.Sprintf("low_balance_lines[%d]", j)
		currency, err := settingsCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		line.Currency = catalog.Currency(currency)
		if err := ledger.ValidateLowBalanceLine(line, field+"."); err != nil {
			return c, err
		}
		c.lowBalanceLines = append(c.lowBalanceLines, line)
	}
	currencies = map[string]bool{}
	for j, line := range params.AmountDueLines {
		field := fmt.Sprintf("amount_due_lines[%d]", j)
		currency, err := settingsCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		line.Currency = catalog.Currency(currency)
		if line.Amount != nil && *line.Amount < 0 {
			return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
		}
		c.amountDueLines = append(c.amountDueLines, line)
	}
	if params.BillingPolicy.Set {
		c.setPolicy = true
		if !params.BillingPolicy.Null {
			name, err := merchantconfig.NormalizeBillingPolicyName(params.BillingPolicy.Value)
			if err != nil {
				return c, apperr.Invalidf("%s", err).WithParam("billing_policy")
			}
			c.policy = &name
		}
	}
	if params.InvoiceProfile.Set {
		c.setProfile = true
		if !params.InvoiceProfile.Null {
			profile, err := validInvoiceProfile(params.InvoiceProfile.Value, "invoice_profile")
			if err != nil {
				return c, err
			}
			c.invoiceProfile = profile
		}
	}
	return c, nil
}

func settingsCurrency(code, param string, seen map[string]bool) (string, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", apperr.Invalidf("currency is required").WithParam(param)
	}
	normalized := moneyutil.NormalizeCurrency(code)
	if err := moneyutil.ValidateCurrency(normalized); err != nil {
		return "", fmt.Errorf("%w: %q", ErrCurrencyUnsupported.WithParam(param), normalized)
	}
	if seen[normalized] {
		return "", apperr.Invalidf("currency %s is named twice", normalized).WithParam(param)
	}
	seen[normalized] = true
	return normalized, nil
}

func validInvoiceProfile(p billing.InvoiceProfile, param string) (*ledger.CustomerInvoiceProfile, error) {
	if p.NetTermsDays < 0 || int64(p.NetTermsDays) > ledger.MaxInvoiceNetTermsDays {
		return nil, apperr.Invalidf("net_terms_days is out of range").WithParam(param + ".net_terms_days")
	}
	if p.CollectionMethod != billing.CollectChargeAutomatically && p.CollectionMethod != billing.CollectSendInvoice {
		return nil, apperr.Invalidf("collection_method is invalid").WithParam(param + ".collection_method")
	}
	contacts := make([]models.InvoiceContact, 0, len(p.BillingContacts))
	for _, contact := range p.BillingContacts {
		email := strings.TrimSpace(contact.Email)
		address, err := mail.ParseAddress(email)
		if err != nil || address.Address != email {
			return nil, apperr.Invalidf("billing contacts need valid email addresses").WithParam(param + ".billing_contacts")
		}
		contacts = append(contacts, models.InvoiceContact{Name: contact.Name, Email: email})
	}
	return &ledger.CustomerInvoiceProfile{
		NetTermsDays: p.NetTermsDays, CollectionMethod: string(p.CollectionMethod), PONumber: p.PONumber,
		Tax: p.Tax, BillingContacts: contacts, Memo: p.Memo,
	}, nil
}

// apply writes one customer's change inside the batch's transaction. A
// cleared credit limit or trust level on a currency with no receivable
// writes nothing: its absence already means none.
func (c customerSettingsChange) apply(ctx context.Context, q *gen.Queries, mid uuid.UUID, now time.Time) error {
	if c.setKey {
		if err := q.SetCustomerKey(ctx, gen.SetCustomerKeyParams{MerchantID: mid, CustomerID: c.customer, Key: c.key}); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "customers_key_key" {
				return ErrCustomerKeyTaken
			}
			return err
		}
	}
	for _, limit := range c.creditLimits {
		if !limit.Inherit {
			if _, err := q.ChooseReceivableBillingMode(ctx, gen.ChooseReceivableBillingModeParams{
				MerchantID: mid, CustomerID: c.customer, Currency: string(limit.Currency), BillingMode: ledger.BillingModeArrears, Now: now,
			}); err != nil {
				return err
			}
		}
		if limit.Inherit {
			if err := q.InheritReceivableCreditLimit(ctx, gen.InheritReceivableCreditLimitParams{MerchantID: mid, CustomerID: c.customer, Currency: string(limit.Currency), Now: now}); err != nil {
				return err
			}
		} else if err := q.SetReceivableCreditLimit(ctx, gen.SetReceivableCreditLimitParams{
			MerchantID: mid, CustomerID: c.customer, Currency: string(limit.Currency), CreditLimit: limit.Amount, Now: now,
		}); err != nil {
			return err
		}
		// A credit line moves what an arrears customer may spend, and may
		// make it one: its alerts are checked again.
		if err := db.MarkBalanceChanged(ctx, q, mid, c.customer, string(limit.Currency)); err != nil {
			return err
		}
	}
	for _, account := range c.usageBilling {
		if _, err := q.ChooseReceivableBillingMode(ctx, gen.ChooseReceivableBillingModeParams{MerchantID: mid, CustomerID: c.customer, Currency: string(account.Currency), BillingMode: ledger.BillingModePrepaid, Now: now}); err != nil {
			return err
		}
		var anchor, next *time.Time
		if account.BillingAnchor.Set && !account.BillingAnchor.Null {
			a := account.BillingAnchor.Value.UTC()
			n := ledger.NextUsageBillingDate(now, a)
			// However often the anchor moves, the period it ends lasts at
			// most retention.MaxPricingPeriod: no read misses its usage.
			switch row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: mid, CustomerID: c.customer, Currency: string(account.Currency)}); {
			case err == nil && row.UsagePeriodStartsAt != nil:
				if limit := row.UsagePeriodStartsAt.UTC().Add(retention.MaxPricingPeriod); n.After(limit) {
					n = limit
				}
			case err != nil && !errors.Is(err, pgx.ErrNoRows):
				return err
			}
			anchor, next = &a, &n
		}
		var minimum *int64
		if account.MinimumInvoiceAmount.Set && !account.MinimumInvoiceAmount.Null {
			v := account.MinimumInvoiceAmount.Value
			minimum = &v
		}
		if err := q.UpdateUsageBillingAccount(ctx, gen.UpdateUsageBillingAccountParams{MerchantID: mid, CustomerID: c.customer, Currency: string(account.Currency), SetAnchor: account.BillingAnchor.Set, Anchor: anchor, NextBillAt: next, SetMinimum: account.MinimumInvoiceAmount.Set, MinimumInvoiceAmount: minimum, Now: now}); err != nil {
			return err
		}
	}
	if err := ledger.SetLowBalanceLinesTx(ctx, q, mid, c.customer, c.lowBalanceLines); err != nil {
		return err
	}
	for _, line := range c.amountDueLines {
		if err := q.SetReceivableDueAlertAmount(ctx, gen.SetReceivableDueAlertAmountParams{MerchantID: mid, CustomerID: c.customer, Currency: string(line.Currency),
			Amount: line.Amount, Now: now}); err != nil {
			return err
		}
		if err := db.MarkBalanceChanged(ctx, q, mid, c.customer, string(line.Currency)); err != nil {
			return err
		}
	}
	for _, level := range c.trustLevels {
		if level.TrustLevel != "" {
			if _, err := q.ChooseReceivableBillingMode(ctx, gen.ChooseReceivableBillingModeParams{
				MerchantID: mid, CustomerID: c.customer, Currency: string(level.Currency), BillingMode: ledger.BillingModePrepaid, Now: now,
			}); err != nil {
				return err
			}
		}
		if err := q.SetReceivableAssignedTier(ctx, gen.SetReceivableAssignedTierParams{
			MerchantID: mid, CustomerID: c.customer, Currency: string(level.Currency), Tier: level.TrustLevel, Now: now,
		}); err != nil {
			return err
		}
	}
	if c.setPolicy {
		if _, err := q.SetCustomerBillingPolicy(ctx, gen.SetCustomerBillingPolicyParams{MerchantID: mid, CustomerID: c.customer, Policy: c.policy}); err != nil {
			return err
		}
	}
	if c.setProfile {
		if err := ledger.PutInvoiceProfileTx(ctx, q, mid, c.customer, c.invoiceProfile); err != nil {
			return err
		}
		// How an open usage invoice is collected follows the profile from its
		// next step; what it bills stays as issued. No profile is charged
		// automatically, under the merchant's usage terms only.
		method := ledger.CollectionChargeAutomatically
		if c.invoiceProfile != nil {
			method = c.invoiceProfile.CollectionMethod
		}
		if _, err := q.FollowUsageCollectionMethod(ctx, gen.FollowUsageCollectionMethodParams{MerchantID: mid, CustomerID: c.customer, CollectionMethod: method,
			Currencies: c.termed, Now: now}); err != nil {
			return err
		}
	}
	return nil
}

// customerSettings reads the customers' settings documents.
func customerSettings(ctx context.Context, q *gen.Queries, mid uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]billing.CustomerSettings, error) {
	out := make(map[uuid.UUID]billing.CustomerSettings, len(customers))
	for _, id := range customers {
		out[id] = billing.CustomerSettings{CreditLimits: []billing.CreditLimit{}, TrustLevels: []billing.TrustLevel{}, LowBalanceLines: []billing.LowBalanceLine{},
			AmountDueLines: []billing.AmountDueLine{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	accounts, err := q.ListCustomerSettingsReceivables(ctx, gen.ListCustomerSettingsReceivablesParams{MerchantID: mid, CustomerIds: customers, RowLimit: int32(len(customers) * len(catalog.Currencies()))}) // #nosec G115 -- customers is at most 100 ids or one page (MaxPageLimit), times the currency registry
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		doc := out[a.CustomerID]
		if a.CreditLimit != nil {
			doc.CreditLimits = append(doc.CreditLimits, billing.CreditLimit{Currency: catalog.Currency(a.Currency), Amount: *a.CreditLimit})
		}
		if a.AssignedTier != nil {
			doc.TrustLevels = append(doc.TrustLevels, billing.TrustLevel{Currency: catalog.Currency(a.Currency), TrustLevel: *a.AssignedTier})
		}
		if a.DueAlertAmount != nil {
			doc.AmountDueLines = append(doc.AmountDueLines, billing.AmountDueLine{Currency: catalog.Currency(a.Currency), Amount: a.DueAlertAmount})
		}
		out[a.CustomerID] = doc
	}
	usageAccounts, err := q.ListCustomerUsageBilling(ctx, gen.ListCustomerUsageBillingParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, account := range usageAccounts {
		doc := out[account.CustomerID]
		if account.UsageBillingAnchor != nil {
			v := account.UsageBillingAnchor.UTC()
			account.UsageBillingAnchor = &v
		}
		if account.UsageNextBillAt != nil {
			v := account.UsageNextBillAt.UTC()
			account.UsageNextBillAt = &v
		}
		doc.UsageBilling = append(doc.UsageBilling, billing.UsageBillingAccount{Currency: catalog.Currency(account.Currency), BillingAnchor: account.UsageBillingAnchor, NextBillAt: account.UsageNextBillAt, MinimumInvoiceAmount: account.UsageMinimumInvoiceAmount})
		out[account.CustomerID] = doc
	}
	lines, err := q.ListCustomerLowBalanceAmounts(ctx, gen.ListCustomerLowBalanceAmountsParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		doc := out[l.CustomerID]
		var amounts map[string]int64
		if err := models.FromJSONB(l.LowBalanceAmounts, &amounts, "low_balance_amounts"); err != nil {
			return nil, err
		}
		for _, currency := range slices.Sorted(maps.Keys(amounts)) {
			amount := amounts[currency]
			doc.LowBalanceLines = append(doc.LowBalanceLines, billing.LowBalanceLine{Currency: catalog.Currency(currency), Amount: &amount})
		}
		out[l.CustomerID] = doc
	}
	policies, err := q.ListCustomerBillingPolicyAssignments(ctx, gen.ListCustomerBillingPolicyAssignmentsParams{MerchantID: mid, CustomerIds: customers, RowLimit: int32(len(customers))}) // #nosec G115 -- customers is at most 100 ids or one page (MaxPageLimit)
	if err != nil {
		return nil, err
	}
	for _, p := range policies {
		doc := out[p.CustomerID]
		name := p.PolicyName
		doc.BillingPolicy = &name
		out[p.CustomerID] = doc
	}
	profiles, err := ledger.InvoiceProfilesTx(ctx, q, mid, customers)
	if err != nil {
		return nil, err
	}
	for id, p := range profiles {
		doc := out[id]
		doc.InvoiceProfile = invoiceProfileView(p)
		out[id] = doc
	}
	return out, nil
}

func invoiceProfileView(p *ledger.CustomerInvoiceProfile) *billing.InvoiceProfile {
	contacts := make([]billing.InvoiceContact, 0, len(p.BillingContacts))
	for _, c := range p.BillingContacts {
		contacts = append(contacts, billing.InvoiceContact{Name: c.Name, Email: c.Email})
	}
	tax := p.Tax
	if tax == nil {
		tax = map[string]any{}
	}
	return &billing.InvoiceProfile{
		NetTermsDays: p.NetTermsDays, CollectionMethod: billing.InvoiceCollectionMethod(p.CollectionMethod), PONumber: p.PONumber,
		Tax: tax, BillingContacts: contacts, Memo: p.Memo,
	}
}
