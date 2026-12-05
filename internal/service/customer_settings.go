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
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/customerkey"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ErrCustomerKeyTaken is a key another customer of the merchant holds.
var ErrCustomerKeyTaken = apperr.New(http.StatusConflict, billing.CodeCustomerKeyTaken, "another customer of the merchant holds the key").WithParam("key")

// UpdateCustomer changes one customer's key and settings and returns them.
// The change is validated whole before anything is written; a customer
// OpenRails has not seen is created.
func (s *Service) UpdateCustomer(ctx context.Context, customer billing.CustomerID, params billing.UpdateCustomerParams) (*billing.CustomerSettingsResult, error) {
	if customer.IsZero() {
		return nil, apperr.Invalidf("customer_id is required").WithParam("customer_id")
	}
	reg, err := s.currencyRegistry(ctx)
	if err != nil {
		return nil, err
	}
	change, err := validateCustomerSettings(reg, customer.UUID(), params)
	if err != nil {
		return nil, err
	}
	// A low-balance line names a unit the merchant declares.
	for j, line := range change.lowBalanceLines {
		if _, err := s.balanceCurrency(ctx, fmt.Sprintf("low_balance_lines[%d].currency", j), string(line.Currency)); err != nil {
			return nil, err
		}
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
	if len(change.creditLimits) > 0 || len(change.usageBilling) > 0 {
		unlock, err := s.rt.DB.LockUsagePolicy(ctx, mid)
		if err != nil {
			return nil, err
		}
		defer unlock()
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
		// Validate abuse-limit allowance overrides against live catalog definitions:
		// every referenced allowance must exist AND have overage: refuse.
		// Purchased plan allowances (overage: charge) are governed solely by
		// entitlements, never customer risk overrides.
		for i, ov := range change.allowanceOverrides {
			field := fmt.Sprintf("allowance_overrides[%d].allowance", i)
			def, err := allowances.Get(ctx, q, mid.UUID(), ov.allowance)
			if errors.Is(err, allowances.ErrNotFound) {
				return apperr.Invalidf("unknown allowance %q", ov.allowance).WithParam(field)
			}
			if err != nil {
				return err
			}
			if def.Charge() {
				return apperr.Invalidf("allowance %q has overage: charge (purchased plan allowance) and cannot be overridden per customer; purchased plan allowances are governed by entitlements, not customer risk overrides", ov.allowance).WithParam(field)
			}
			if !ov.inherit {
				parsed, err := moneyutil.ParseUnitWire(reg, def.Unit, ov.rawAmount)
				if err != nil {
					return apperr.Invalidf("amount: %v", err).WithParam(fmt.Sprintf("allowance_overrides[%d].amount", i))
				}
				if parsed < 0 {
					return apperr.Invalidf("amount must be nonnegative").WithParam(fmt.Sprintf("allowance_overrides[%d].amount", i))
				}
				change.allowanceOverrides[i].amount = parsed
			}
		}
		applyFn := func() error { return change.apply(ctx, q, mid.UUID(), reg, now) }
		if change.changesDelinquency() {
			if err := delinquency.CustomerChange(ctx, s.rt.DB.NewWithPgxTx(tx), change.customer, now, applyFn); err != nil {
				return err
			}
		} else if err := applyFn(); err != nil {
			return err
		}
		if len(change.creditLimits) > 0 || len(change.usageBilling) > 0 {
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
		settings, err := customerSettings(ctx, q, mid.UUID(), reg, []uuid.UUID{change.customer})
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
	currency, err := lowLineCurrency(currency, "currency", map[string]bool{})
	if err != nil {
		return nil, err
	}
	if currency, err = s.balanceCurrency(ctx, "currency", currency); err != nil {
		return nil, err
	}
	reg, err := s.currencyRegistry(ctx)
	if err != nil {
		return nil, err
	}
	line := billing.LowBalanceLine{Currency: catalog.Currency(currency), Amount: params.Amount}
	if err := ledger.ValidateLowBalanceLine(reg, line, ""); err != nil {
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
		return ledger.SetLowBalanceLinesTx(ctx, q, mid.UUID(), customer.UUID(), reg, []billing.LowBalanceLine{line})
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

type parsedCreditLimit struct {
	currency string
	amount   int64
	inherit  bool
}

type parsedAmountDueLine struct {
	currency string
	amount   *int64
}

type parsedUsageBillingUpdate struct {
	currency             string
	billingAnchor        catalog.Field[time.Time]
	minimumInvoiceAmount catalog.Field[int64]
	collectionThreshold  catalog.Field[int64]
	delinquencyGraceDays catalog.Field[int]
	delinquencyFloor     catalog.Field[int64]
}

type parsedAllowanceOverride struct {
	allowance string
	rawAmount catalog.Decimal
	amount    int64
	inherit   bool
}

// customerSettingsChange is one validated, canonical change.
type customerSettingsChange struct {
	customer              uuid.UUID
	setKey                bool
	key                   *string
	creditLimits          []parsedCreditLimit
	lowBalanceLines       []billing.LowBalanceLine
	amountDueLines        []parsedAmountDueLine
	setProfile            bool
	invoiceProfile        *ledger.CustomerInvoiceProfile
	usageBilling          []parsedUsageBillingUpdate
	setUsageSuspended     bool
	usageSuspended        bool
	usageSuspensionReason *string
	allowanceOverrides    []parsedAllowanceOverride
	// termed are the currencies the merchant's usage terms cover.
	termed []string
}

func (c customerSettingsChange) changesDelinquency() bool {
	for _, u := range c.usageBilling {
		if u.delinquencyGraceDays.Set || u.delinquencyFloor.Set {
			return true
		}
	}
	return false
}

const maxUsageSuspensionReasonBytes = 500
const maxDelinquencyGraceDays = 3650

func validateCustomerSettings(reg currency.Registry, customer uuid.UUID, params billing.UpdateCustomerParams) (customerSettingsChange, error) {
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
		cur, err := settingsCurrency(string(account.Currency), field+".currency", usageCurrencies)
		if err != nil {
			return c, err
		}
		parsed := parsedUsageBillingUpdate{
			currency:             cur,
			billingAnchor:        account.BillingAnchor,
			delinquencyGraceDays: account.DelinquencyGraceDays,
		}
		if parsed.billingAnchor.Set && !parsed.billingAnchor.Null {
			if parsed.billingAnchor.Value.IsZero() {
				return c, apperr.Invalidf("billing_anchor must be a timestamp").WithParam(field + ".billing_anchor")
			}
			parsed.billingAnchor.Value = parsed.billingAnchor.Value.UTC()
		}
		if account.MinimumInvoiceAmount.Set {
			parsed.minimumInvoiceAmount.Set = true
			parsed.minimumInvoiceAmount.Null = account.MinimumInvoiceAmount.Null
			if !account.MinimumInvoiceAmount.Null {
				n, err := moneyutil.ParseWire(cur, account.MinimumInvoiceAmount.Value)
				if err != nil {
					return c, apperr.Invalidf("minimum_invoice_amount: %v", err).WithParam(field + ".minimum_invoice_amount")
				}
				if n < 0 {
					return c, apperr.Invalidf("minimum_invoice_amount must be nonnegative").WithParam(field + ".minimum_invoice_amount")
				}
				parsed.minimumInvoiceAmount.Value = n
			}
		}
		if account.CollectionThreshold.Set {
			parsed.collectionThreshold.Set = true
			parsed.collectionThreshold.Null = account.CollectionThreshold.Null
			if !account.CollectionThreshold.Null {
				n, err := moneyutil.ParseWire(cur, account.CollectionThreshold.Value)
				if err != nil {
					return c, apperr.Invalidf("collection_threshold: %v", err).WithParam(field + ".collection_threshold")
				}
				if n < 0 {
					return c, apperr.Invalidf("collection_threshold must be nonnegative").WithParam(field + ".collection_threshold")
				}
				parsed.collectionThreshold.Value = n
			}
		}
		if parsed.delinquencyGraceDays.Set && !parsed.delinquencyGraceDays.Null && (parsed.delinquencyGraceDays.Value < 0 || parsed.delinquencyGraceDays.Value > maxDelinquencyGraceDays) {
			return c, apperr.Invalidf("delinquency_grace_days must be 0 to %d days", maxDelinquencyGraceDays).WithParam(field + ".delinquency_grace_days")
		}
		if account.DelinquencyFloor.Set {
			parsed.delinquencyFloor.Set = true
			parsed.delinquencyFloor.Null = account.DelinquencyFloor.Null
			if !account.DelinquencyFloor.Null {
				n, err := moneyutil.ParseWire(cur, account.DelinquencyFloor.Value)
				if err != nil {
					return c, apperr.Invalidf("delinquency_floor: %v", err).WithParam(field + ".delinquency_floor")
				}
				if n < 0 {
					return c, apperr.Invalidf("delinquency_floor must be nonnegative").WithParam(field + ".delinquency_floor")
				}
				parsed.delinquencyFloor.Value = n
			}
		}
		c.usageBilling = append(c.usageBilling, parsed)
	}
	currencies := map[string]bool{}
	for j, limit := range params.CreditLimits {
		field := fmt.Sprintf("credit_limits[%d]", j)
		cur, err := settingsCurrency(string(limit.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		var amount int64
		if limit.Amount != "" {
			amount, err = moneyutil.ParseWire(cur, limit.Amount)
			if err != nil {
				return c, apperr.Invalidf("amount: %v", err).WithParam(field + ".amount")
			}
		}
		if limit.Inherit && amount != 0 {
			return c, apperr.Invalidf("inherit requires amount zero").WithParam(field + ".amount")
		}
		if amount < 0 {
			return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
		}
		c.creditLimits = append(c.creditLimits, parsedCreditLimit{currency: cur, amount: amount, inherit: limit.Inherit})
	}
	currencies = map[string]bool{}
	for j, line := range params.LowBalanceLines {
		field := fmt.Sprintf("low_balance_lines[%d]", j)
		cur, err := lowLineCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		line.Currency = catalog.Currency(cur)
		if err := ledger.ValidateLowBalanceLine(reg, line, field+"."); err != nil {
			return c, err
		}
		c.lowBalanceLines = append(c.lowBalanceLines, line)
	}
	currencies = map[string]bool{}
	for j, line := range params.AmountDueLines {
		field := fmt.Sprintf("amount_due_lines[%d]", j)
		cur, err := settingsCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		var amount *int64
		if line.Amount != nil {
			n, err := moneyutil.ParseWire(cur, *line.Amount)
			if err != nil {
				return c, apperr.Invalidf("amount: %v", err).WithParam(field + ".amount")
			}
			if n < 0 {
				return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
			}
			amount = &n
		}
		c.amountDueLines = append(c.amountDueLines, parsedAmountDueLine{currency: cur, amount: amount})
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
	if params.UsageSuspended != nil {
		c.setUsageSuspended = true
		c.usageSuspended = *params.UsageSuspended
		if params.UsageSuspensionReason != nil {
			reason := strings.TrimSpace(*params.UsageSuspensionReason)
			if !c.usageSuspended && reason != "" {
				return c, apperr.Invalidf("usage_suspension_reason cannot be set when usage_suspended is false").WithParam("usage_suspension_reason")
			}
			if len(reason) > maxUsageSuspensionReasonBytes {
				return c, apperr.Invalidf("usage_suspension_reason must be at most %d bytes", maxUsageSuspensionReasonBytes).WithParam("usage_suspension_reason")
			}
			if reason != "" {
				c.usageSuspensionReason = &reason
			}
		}
	} else if params.UsageSuspensionReason != nil {
		return c, apperr.Invalidf("usage_suspension_reason requires usage_suspended: true").WithParam("usage_suspension_reason")
	}
	seenAllowances := map[string]bool{}
	for i, ov := range params.AllowanceOverrides {
		field := fmt.Sprintf("allowance_overrides[%d]", i)
		key := strings.TrimSpace(ov.Allowance)
		if key == "" {
			return c, apperr.Invalidf("allowance is required").WithParam(field + ".allowance")
		}
		if seenAllowances[key] {
			return c, apperr.Invalidf("allowance %q is named twice", key).WithParam(field + ".allowance")
		}
		seenAllowances[key] = true
		if ov.Inherit {
			if ov.Amount != "" && (!ov.Amount.Valid() || !ov.Amount.IsZero()) {
				return c, apperr.Invalidf("inherit requires amount zero").WithParam(field + ".amount")
			}
		} else {
			if !ov.Amount.Valid() {
				return c, apperr.Invalidf("amount must be a valid decimal").WithParam(field + ".amount")
			}
			if ov.Amount.Sign() < 0 {
				return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
			}
		}
		c.allowanceOverrides = append(c.allowanceOverrides, parsedAllowanceOverride{allowance: key, rawAmount: ov.Amount, inherit: ov.Inherit})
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

// lowLineCurrency is a low-balance line's currency: any registry currency or
// merchant-defined unit that a billing credit balance can hold.
func lowLineCurrency(code, param string, seen map[string]bool) (string, error) {
	normalized := moneyutil.NormalizeCurrency(strings.TrimSpace(code))
	if normalized == "" {
		return "", apperr.Invalidf("currency is required").WithParam(param)
	}
	if moneyutil.ValidateCurrency(normalized) != nil && !currency.IsUnitCode(normalized) {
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
// cleared credit limit on a currency with no receivable
// writes nothing: its absence already means none.
func (c customerSettingsChange) apply(ctx context.Context, q *gen.Queries, mid uuid.UUID, reg currency.Registry, now time.Time) error {
	if c.setKey {
		if err := q.SetCustomerKey(ctx, gen.SetCustomerKeyParams{MerchantID: mid, CustomerID: c.customer, Key: c.key}); err != nil {
			if constraint, ok := db.UniqueViolation(err); ok && constraint == "customers_key_key" {
				return ErrCustomerKeyTaken
			}
			return err
		}
	}
	for _, limit := range c.creditLimits {
		if !limit.inherit {
			if _, err := q.ChooseReceivableBillingMode(ctx, gen.ChooseReceivableBillingModeParams{
				MerchantID: mid, CustomerID: c.customer, Currency: limit.currency, BillingMode: ledger.BillingModeArrears, Now: now,
			}); err != nil {
				return err
			}
		}
		if limit.inherit {
			if err := q.InheritReceivableCreditLimit(ctx, gen.InheritReceivableCreditLimitParams{MerchantID: mid, CustomerID: c.customer, Currency: limit.currency, Now: now}); err != nil {
				return err
			}
		} else if err := q.SetReceivableCreditLimit(ctx, gen.SetReceivableCreditLimitParams{
			MerchantID: mid, CustomerID: c.customer, Currency: limit.currency, CreditLimit: limit.amount, Now: now,
		}); err != nil {
			return err
		}
		// A credit line moves what an arrears customer may spend, and may
		// make it one: its alerts are checked again.
		if err := db.MarkBalanceChanged(ctx, q, mid, c.customer, limit.currency); err != nil {
			return err
		}
	}
	for _, account := range c.usageBilling {
		if _, err := q.ChooseReceivableBillingMode(ctx, gen.ChooseReceivableBillingModeParams{MerchantID: mid, CustomerID: c.customer, Currency: account.currency, BillingMode: ledger.BillingModePrepaid, Now: now}); err != nil {
			return err
		}
		var anchor, next *time.Time
		if account.billingAnchor.Set && !account.billingAnchor.Null {
			a := account.billingAnchor.Value.UTC()
			n := ledger.NextUsageBillingDate(now, a)
			// However often the anchor moves, the period it ends lasts at
			// most retention.MaxPricingPeriod: no read misses its usage.
			switch row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: mid, CustomerID: c.customer, Currency: account.currency}); {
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
		if account.minimumInvoiceAmount.Set && !account.minimumInvoiceAmount.Null {
			v := account.minimumInvoiceAmount.Value
			minimum = &v
		}
		var collectionThreshold *int64
		if account.collectionThreshold.Set && !account.collectionThreshold.Null {
			v := account.collectionThreshold.Value
			collectionThreshold = &v
		}
		var graceDays *int32
		if account.delinquencyGraceDays.Set && !account.delinquencyGraceDays.Null {
			v := int32(account.delinquencyGraceDays.Value) // #nosec G115 -- validated 0 to 3650
			graceDays = &v
		}
		var delinquencyFloor *int64
		if account.delinquencyFloor.Set && !account.delinquencyFloor.Null {
			v := account.delinquencyFloor.Value
			delinquencyFloor = &v
		}
		if err := q.UpdateUsageBillingAccount(ctx, gen.UpdateUsageBillingAccountParams{
			MerchantID: mid, CustomerID: c.customer, Currency: account.currency,
			SetAnchor: account.billingAnchor.Set, Anchor: anchor, NextBillAt: next,
			SetMinimum: account.minimumInvoiceAmount.Set, MinimumInvoiceAmount: minimum,
			SetCollectionThreshold: account.collectionThreshold.Set, CollectionThreshold: collectionThreshold,
			SetDelinquencyGraceDays: account.delinquencyGraceDays.Set, DelinquencyGraceDays: graceDays,
			SetDelinquencyFloor: account.delinquencyFloor.Set, DelinquencyFloor: delinquencyFloor,
			Now: now,
		}); err != nil {
			return err
		}
	}
	if c.setUsageSuspended {
		if err := q.SetCustomerUsageSuspended(ctx, gen.SetCustomerUsageSuspendedParams{
			MerchantID: mid, CustomerID: c.customer, Suspended: c.usageSuspended, Reason: c.usageSuspensionReason, Now: now,
		}); err != nil {
			return err
		}
	}
	for _, ov := range c.allowanceOverrides {
		if ov.inherit {
			if err := q.DeleteCustomerAllowanceOverride(ctx, gen.DeleteCustomerAllowanceOverrideParams{
				MerchantID: mid, CustomerID: c.customer, AllowanceKey: ov.allowance,
			}); err != nil {
				return err
			}
		} else {
			if err := q.UpsertCustomerAllowanceOverride(ctx, gen.UpsertCustomerAllowanceOverrideParams{
				MerchantID: mid, CustomerID: c.customer, AllowanceKey: ov.allowance, Amount: ov.amount, Now: now,
			}); err != nil {
				return err
			}
		}
	}
	if err := ledger.SetLowBalanceLinesTx(ctx, q, mid, c.customer, reg, c.lowBalanceLines); err != nil {
		return err
	}
	for _, line := range c.amountDueLines {
		if err := q.SetReceivableDueAlertAmount(ctx, gen.SetReceivableDueAlertAmountParams{MerchantID: mid, CustomerID: c.customer, Currency: line.currency,
			Amount: line.amount, Now: now}); err != nil {
			return err
		}
		if err := db.MarkBalanceChanged(ctx, q, mid, c.customer, line.currency); err != nil {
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
func customerSettings(ctx context.Context, q *gen.Queries, mid uuid.UUID, reg currency.Registry, customers []uuid.UUID) (map[uuid.UUID]billing.CustomerSettings, error) {
	out := make(map[uuid.UUID]billing.CustomerSettings, len(customers))
	for _, id := range customers {
		out[id] = billing.CustomerSettings{
			CreditLimits:       []billing.CreditLimit{},
			LowBalanceLines:    []billing.LowBalanceLine{},
			AmountDueLines:     []billing.AmountDueLine{},
			AllowanceOverrides: []billing.CustomerAllowanceOverride{},
		}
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
			doc.CreditLimits = append(doc.CreditLimits, billing.CreditLimit{Currency: catalog.Currency(a.Currency), Amount: moneyutil.FormatWire(*a.CreditLimit, a.Currency)})
		}
		if a.DueAlertAmount != nil {
			doc.AmountDueLines = append(doc.AmountDueLines, billing.AmountDueLine{Currency: catalog.Currency(a.Currency), Amount: moneyutil.FormatWirePtr(a.DueAlertAmount, a.Currency)})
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
		var graceDays *int
		if account.DelinquencyGraceDays != nil {
			v := int(*account.DelinquencyGraceDays)
			graceDays = &v
		}
		doc.UsageBilling = append(doc.UsageBilling, billing.UsageBillingAccount{
			Currency:             catalog.Currency(account.Currency),
			BillingAnchor:        account.UsageBillingAnchor,
			NextBillAt:           account.UsageNextBillAt,
			MinimumInvoiceAmount: moneyutil.FormatWirePtr(account.UsageMinimumInvoiceAmount, account.Currency),
			CollectionThreshold:  moneyutil.FormatWirePtr(account.UsageCollectionThreshold, account.Currency),
			DelinquencyGraceDays: graceDays,
			DelinquencyFloor:     moneyutil.FormatWirePtr(account.DelinquencyFloor, account.Currency),
		})
		out[account.CustomerID] = doc
	}
	suspendedRows, err := q.ListCustomersUsageSuspended(ctx, gen.ListCustomersUsageSuspendedParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, s := range suspendedRows {
		doc := out[s.CustomerID]
		doc.UsageSuspended = true
		if s.UsageSuspendedAt != nil {
			t := s.UsageSuspendedAt.UTC()
			doc.UsageSuspendedAt = &t
		}
		doc.UsageSuspensionReason = s.UsageSuspensionReason
		out[s.CustomerID] = doc
	}
	overrideRows, err := q.ListCustomersAllowanceOverrides(ctx, gen.ListCustomersAllowanceOverridesParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	var unitByAllowance map[string]string
	if len(overrideRows) > 0 {
		defs, err := allowances.Definitions(ctx, q, mid)
		if err != nil {
			return nil, err
		}
		unitByAllowance = make(map[string]string, len(defs))
		for _, def := range defs {
			unitByAllowance[def.Key] = def.Unit
		}
	}
	for _, ov := range overrideRows {
		doc := out[ov.CustomerID]
		doc.AllowanceOverrides = append(doc.AllowanceOverrides, billing.CustomerAllowanceOverride{
			Allowance: ov.AllowanceKey,
			Amount:    moneyutil.FormatUnitWire(reg, ov.Amount, unitByAllowance[ov.AllowanceKey]),
		})
		out[ov.CustomerID] = doc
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
		for _, cur := range slices.Sorted(maps.Keys(amounts)) {
			amt := moneyutil.FormatWireIn(reg, amounts[cur], cur)
			doc.LowBalanceLines = append(doc.LowBalanceLines, billing.LowBalanceLine{Currency: catalog.Currency(cur), Amount: &amt})
		}
		out[l.CustomerID] = doc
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
