package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/mail"
	"slices"
	"strconv"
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
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/delinquency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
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
	reg, err := s.merchantUnits(ctx)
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
	settings, err := s.merchantSettings(ctx)
	if err != nil {
		return nil, err
	}
	if err := change.resolveLimits(settings, params.Limits); err != nil {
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
		before, err := customerSettings(ctx, q, mid.UUID(), []uuid.UUID{change.customer}, settings)
		if err != nil {
			return err
		}
		apply := func() error { return change.apply(ctx, q, mid.UUID(), reg, now) }
		if change.delinquencyTerms {
			// A grace or floor of its own may make the customer delinquent,
			// or no longer.
			apply = func() error {
				return delinquency.CustomerChange(ctx, s.rt.DB.NewWithPgxTx(tx), change.customer, now, func() error { return change.apply(ctx, q, mid.UUID(), reg, now) })
			}
		}
		if err := apply(); err != nil {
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
		after, err := customerSettings(ctx, q, mid.UUID(), []uuid.UUID{change.customer}, settings)
		if err != nil {
			return err
		}
		out.Settings = after[change.customer]
		fields, err := trustChanges(before[change.customer], out.Settings)
		if err != nil {
			return err
		}
		if len(fields) > 0 {
			p := history.ProvenanceAt(ctx, now)
			p.Reason = change.reason
			if err := history.Record(ctx, q, mid.UUID(), p, history.Entry{ObjectType: billing.LogObjectCustomer, ObjectID: change.customer.String(),
				Action: billing.LogActionUpdate, Changes: history.Fields{Version: history.Version, Fields: fields}}); err != nil {
				return err
			}
		}
		if updated := change.updatedFields(); len(updated) > 0 {
			if err := hostevents.RecordCustomerUpdated(ctx, q, mid.UUID(), change.customer, updated, now, "customer.updated:"+change.customer.String()+":"+uuidutil.NewV7().String()); err != nil {
				return err
			}
		}
		row, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: change.customer})
		out.Key = row.Key
		out.TaxAddress = tax.ParseStoredAddress(row.TaxAddress)
		out.TaxID = tax.TaxIDFromCustomer(row.TaxIDType, row.TaxIDValue)
		out.TaxExempt = billing.TaxExempt(row.TaxExempt)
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
	reg, err := s.merchantUnits(ctx)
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
		if err := ledger.SetLowBalanceLinesTx(ctx, q, mid.UUID(), customer.UUID(), reg, []billing.LowBalanceLine{line}); err != nil {
			return err
		}
		return hostevents.RecordCustomerUpdated(ctx, q, mid.UUID(), customer.UUID(), []string{"low_balance_lines"}, s.now(), "customer.updated:"+customer.String()+":"+uuidutil.NewV7().String())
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

// merchantSettings are the settings of the merchant in context; a merchant
// with none bound reads as having none.
func (s *Service) merchantSettings(ctx context.Context) (merchantconfig.Settings, error) {
	settings, err := merchantconfig.NewStore(s.rt.DB).Settings(ctx)
	if errors.Is(err, merchantconfig.ErrNoSettings) {
		return merchantconfig.Settings{}, nil
	}
	return settings, err
}

// customerSettingsChange is one validated, canonical change.
type customerSettingsChange struct {
	customer        uuid.UUID
	setKey          bool
	key             *string
	creditLimits    []creditLimitChange
	lowBalanceLines []billing.LowBalanceLine
	amountDueLines  []amountDueLineChange
	setProfile      bool
	invoiceProfile  *ledger.CustomerInvoiceProfile
	usageBilling    []usageBillingChange
	// termed are the currencies the merchant's usage terms cover.
	termed []string
	// suspend sets (a reason) or lifts (nil) the usage suspension, when
	// setSuspension.
	setSuspension bool
	suspend       *string
	limits        []customerLimitChange
	// delinquencyTerms: the change sets a delinquency grace or floor.
	delinquencyTerms bool
	setTaxAddress    bool
	taxAddress       *billing.TaxAddress
	setTaxID         bool
	taxID            *billing.TaxID
	setTaxExempt     bool
	taxExempt        billing.TaxExempt
	reason           string
}

func (c customerSettingsChange) updatedFields() []string {
	var out []string
	if c.setKey {
		out = append(out, "key")
	}
	if len(c.creditLimits) > 0 {
		out = append(out, "credit_limits")
	}
	if len(c.lowBalanceLines) > 0 {
		out = append(out, "low_balance_lines")
	}
	if len(c.amountDueLines) > 0 {
		out = append(out, "amount_due_lines")
	}
	if c.setProfile {
		out = append(out, "invoice_profile")
	}
	if len(c.usageBilling) > 0 {
		out = append(out, "usage_billing")
	}
	if c.setSuspension {
		out = append(out, "usage_suspension")
	}
	if len(c.limits) > 0 {
		out = append(out, "limits")
	}
	if c.setTaxAddress {
		out = append(out, "tax_address")
	}
	if c.setTaxID {
		out = append(out, "tax_id")
	}
	if c.setTaxExempt {
		out = append(out, "tax_exempt")
	}
	return out
}

// creditLimitChange, amountDueLineChange and usageBillingChange are a
// change's credit limits, amount-due lines and usage terms with their
// amounts in native units of their currency.
type creditLimitChange struct {
	Currency catalog.Currency
	Amount   int64
	Inherit  bool
}

type amountDueLineChange struct {
	Currency catalog.Currency
	Amount   *int64
}

type usageBillingChange struct {
	Currency             catalog.Currency
	BillingAnchor        catalog.Field[time.Time]
	MinimumInvoiceAmount catalog.Field[int64]
	CollectionThreshold  catalog.Field[int64]
	DelinquencyGraceDays catalog.Field[int]
	DelinquencyFloor     catalog.Field[int64]
}

// nativeField is f in native units of currency, refusing a negative amount.
func nativeField(f catalog.Field[catalog.Decimal], currency, param string) (catalog.Field[int64], error) {
	if !f.Set || f.Null {
		return catalog.Field[int64]{Set: f.Set, Null: f.Null}, nil
	}
	n, err := moneyutil.ParseMoney(currency, f.Value)
	switch {
	case err != nil:
		return catalog.Field[int64]{}, apperr.Invalidf("%s: %v", param, err).WithParam(param)
	case n < 0:
		return catalog.Field[int64]{}, apperr.Invalidf("%s must be nonnegative", param).WithParam(param)
	}
	return catalog.Value(n), nil
}

// customerLimitChange sets a customer's own amount on a limit, native, or
// drops it.
type customerLimitChange struct {
	key     string
	amount  int64
	inherit bool
}

// maxReasonBytes bounds the reason a change of a customer's terms records.
const maxReasonBytes = 1000

// resolveLimits checks each limit change against the merchant's limits: a
// limit the merchant does not declare is refused, and an amount takes the
// limit's form.
func (c *customerSettingsChange) resolveLimits(settings merchantconfig.Settings, updates []billing.CustomerLimitUpdate) error {
	seen := map[string]bool{}
	for i, u := range updates {
		field := fmt.Sprintf("limits[%d]", i)
		key := strings.TrimSpace(u.Key)
		limit, ok := settings.LimitOf(key)
		switch {
		case !ok:
			return apperr.Invalidf("the merchant declares no limit %q: a customer's own amount is for the merchant's limits, never a catalog allowance", key).WithParam(field + ".key")
		case seen[key]:
			return apperr.Invalidf("limit %q is named twice", key).WithParam(field + ".key")
		case u.Inherit && u.Amount != "":
			return apperr.Invalidf("inherit takes no amount").WithParam(field + ".amount")
		}
		seen[key] = true
		change := customerLimitChange{key: key, inherit: u.Inherit}
		if !u.Inherit {
			amount, err := limit.LimitAmount(u.Amount)
			if err != nil {
				return apperr.Invalidf("%s", err).WithParam(field + ".amount")
			}
			change.amount = amount
		}
		c.limits = append(c.limits, change)
	}
	return nil
}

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
	// trust: the change sets terms a trust system owns, which need a reason.
	trust := len(params.CreditLimits) > 0 || len(params.Limits) > 0 || params.UsageSuspended != nil
	usageCurrencies := map[string]bool{}
	for i, account := range params.UsageBilling {
		field := fmt.Sprintf("usage_billing[%d]", i)
		code, err := settingsCurrency(string(account.Currency), field+".currency", usageCurrencies)
		if err != nil {
			return c, err
		}
		change := usageBillingChange{Currency: catalog.Currency(code), BillingAnchor: account.BillingAnchor, DelinquencyGraceDays: account.DelinquencyGraceDays}
		if change.BillingAnchor.Set && !change.BillingAnchor.Null {
			if change.BillingAnchor.Value.IsZero() {
				return c, apperr.Invalidf("billing_anchor must be a timestamp").WithParam(field + ".billing_anchor")
			}
			change.BillingAnchor.Value = change.BillingAnchor.Value.UTC()
		}
		if change.MinimumInvoiceAmount, err = nativeField(account.MinimumInvoiceAmount, code, field+".minimum_invoice_amount"); err != nil {
			return c, err
		}
		if change.CollectionThreshold, err = nativeField(account.CollectionThreshold, code, field+".collection_threshold"); err != nil {
			return c, err
		}
		if change.DelinquencyFloor, err = nativeField(account.DelinquencyFloor, code, field+".delinquency_floor"); err != nil {
			return c, err
		}
		if g := account.DelinquencyGraceDays; g.Set && !g.Null && (g.Value < 0 || g.Value > maxCustomerGraceDays) {
			return c, apperr.Invalidf("delinquency_grace_days must be 0 to %d", maxCustomerGraceDays).WithParam(field + ".delinquency_grace_days")
		}
		c.delinquencyTerms = c.delinquencyTerms || account.DelinquencyGraceDays.Set || account.DelinquencyFloor.Set
		trust = trust || account.CollectionThreshold.Set || account.DelinquencyGraceDays.Set || account.DelinquencyFloor.Set
		c.usageBilling = append(c.usageBilling, change)
	}
	currencies := map[string]bool{}
	for j, limit := range params.CreditLimits {
		field := fmt.Sprintf("credit_limits[%d]", j)
		code, err := settingsCurrency(string(limit.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		var amount int64
		if limit.Amount != "" {
			if amount, err = moneyutil.ParseMoney(code, limit.Amount); err != nil {
				return c, apperr.Invalidf("amount: %v", err).WithParam(field + ".amount")
			}
		}
		if limit.Inherit && amount != 0 {
			return c, apperr.Invalidf("inherit requires amount zero").WithParam(field + ".amount")
		}
		if amount < 0 {
			return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
		}
		c.creditLimits = append(c.creditLimits, creditLimitChange{Currency: catalog.Currency(code), Amount: amount, Inherit: limit.Inherit})
	}
	currencies = map[string]bool{}
	for j, line := range params.LowBalanceLines {
		field := fmt.Sprintf("low_balance_lines[%d]", j)
		currency, err := lowLineCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		line.Currency = catalog.Currency(currency)
		if err := ledger.ValidateLowBalanceLine(reg, line, field+"."); err != nil {
			return c, err
		}
		c.lowBalanceLines = append(c.lowBalanceLines, line)
	}
	currencies = map[string]bool{}
	for j, line := range params.AmountDueLines {
		field := fmt.Sprintf("amount_due_lines[%d]", j)
		code, err := settingsCurrency(string(line.Currency), field+".currency", currencies)
		if err != nil {
			return c, err
		}
		change := amountDueLineChange{Currency: catalog.Currency(code)}
		if line.Amount != nil {
			n, err := moneyutil.ParseMoney(code, *line.Amount)
			switch {
			case err != nil:
				return c, apperr.Invalidf("amount: %v", err).WithParam(field + ".amount")
			case n < 0:
				return c, apperr.Invalidf("amount must be nonnegative").WithParam(field + ".amount")
			}
			change.Amount = &n
		}
		c.amountDueLines = append(c.amountDueLines, change)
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
	if params.TaxAddress.Set {
		c.setTaxAddress = true
		if !params.TaxAddress.Null {
			addr, err := tax.NormalizeAddress(&params.TaxAddress.Value, "tax_address")
			if err != nil {
				return c, err
			}
			c.taxAddress = addr
		}
	}
	if params.TaxID.Set {
		c.setTaxID = true
		if !params.TaxID.Null {
			id, err := tax.NormalizeTaxID(&params.TaxID.Value, "tax_id")
			if err != nil {
				return c, err
			}
			c.taxID = id
		}
	}
	if params.TaxExempt != nil {
		exempt, err := tax.NormalizeTaxExempt(*params.TaxExempt)
		if err != nil {
			return c, err
		}
		c.setTaxExempt = true
		c.taxExempt = exempt
	}
	c.reason = strings.TrimSpace(params.Reason)
	switch {
	case len(c.reason) > maxReasonBytes:
		return c, apperr.Invalidf("reason exceeds %d bytes", maxReasonBytes).WithParam("reason")
	case trust && c.reason == "":
		return c, apperr.Invalidf("a change of a credit limit, collection term, limit or usage suspension needs a reason, recorded with who made it").WithParam("reason")
	}
	if params.UsageSuspended != nil {
		c.setSuspension = true
		if *params.UsageSuspended {
			c.suspend = &c.reason
		}
	}
	return c, nil
}

// maxCustomerGraceDays bounds a customer's own delinquency grace.
const maxCustomerGraceDays = 3650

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

// lowLineCurrency is a low-balance line's currency: a wallet's, a registry
// currency or a merchant's unit.
func lowLineCurrency(code, param string, seen map[string]bool) (string, error) {
	normalized := moneyutil.NormalizeCurrency(strings.TrimSpace(code))
	if normalized == "" {
		return "", apperr.Invalidf("currency is required").WithParam(param)
	}
	if moneyutil.ValidateCurrency(normalized) != nil && !currency.IsUnitCode(normalized) {
		return "", apperr.Invalidf("currency %s is neither a registered currency nor a merchant's unit", normalized).WithParam(param)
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
		if err := q.UpdateUsageBillingAccount(ctx, gen.UpdateUsageBillingAccountParams{MerchantID: mid, CustomerID: c.customer, Currency: string(account.Currency),
			SetAnchor: account.BillingAnchor.Set, Anchor: anchor, NextBillAt: next,
			SetMinimum: account.MinimumInvoiceAmount.Set, MinimumInvoiceAmount: fieldValue(account.MinimumInvoiceAmount),
			SetCollectionThreshold: account.CollectionThreshold.Set, CollectionThreshold: fieldValue(account.CollectionThreshold),
			SetDelinquencyGraceDays: account.DelinquencyGraceDays.Set, DelinquencyGraceDays: graceDays(account.DelinquencyGraceDays),
			SetDelinquencyFloor: account.DelinquencyFloor.Set, DelinquencyFloor: fieldValue(account.DelinquencyFloor), Now: now}); err != nil {
			return err
		}
		// A threshold of its own moves when its arrears are collected.
		if account.CollectionThreshold.Set {
			if err := db.MarkBalanceChanged(ctx, q, mid, c.customer, string(account.Currency)); err != nil {
				return err
			}
		}
	}
	if c.setSuspension {
		if _, err := q.SetCustomerUsageSuspension(ctx, gen.SetCustomerUsageSuspensionParams{MerchantID: mid, CustomerID: c.customer, Reason: c.suspend, Now: now}); err != nil {
			return err
		}
	}
	for _, l := range c.limits {
		if l.inherit {
			if err := q.DeleteCustomerLimit(ctx, gen.DeleteCustomerLimitParams{MerchantID: mid, CustomerID: c.customer, LimitKey: l.key}); err != nil {
				return err
			}
			continue
		}
		if err := q.PutCustomerLimit(ctx, gen.PutCustomerLimitParams{MerchantID: mid, CustomerID: c.customer, LimitKey: l.key, Amount: l.amount}); err != nil {
			return err
		}
	}
	if err := ledger.SetLowBalanceLinesTx(ctx, q, mid, c.customer, reg, c.lowBalanceLines); err != nil {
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
	if c.setTaxAddress || c.setTaxID || c.setTaxExempt {
		addrRaw, err := tax.MarshalOptionalJSON(c.taxAddress)
		if err != nil {
			return err
		}
		var idType, idVal *string
		if c.taxID != nil {
			idType, idVal = &c.taxID.Type, &c.taxID.Value
		}
		exempt := string(c.taxExempt)
		if exempt == "" {
			exempt = string(billing.TaxExemptNone)
		}
		if err := q.UpdateCustomerTaxDetails(ctx, gen.UpdateCustomerTaxDetailsParams{
			MerchantID:    mid,
			CustomerID:    c.customer,
			SetTaxAddress: c.setTaxAddress,
			TaxAddress:    addrRaw,
			SetTaxID:      c.setTaxID,
			TaxIDType:     idType,
			TaxIDValue:    idVal,
			SetTaxExempt:  c.setTaxExempt,
			TaxExempt:     exempt,
		}); err != nil {
			return err
		}
	}
	return nil
}

// customerSettings reads the customers' settings documents; merchant gives
// the form each limit's amount is written in (a limit it no longer declares
// is left out).
func customerSettings(ctx context.Context, q *gen.Queries, mid uuid.UUID, customers []uuid.UUID, merchant merchantconfig.Settings) (map[uuid.UUID]billing.CustomerSettings, error) {
	out := make(map[uuid.UUID]billing.CustomerSettings, len(customers))
	for _, id := range customers {
		out[id] = billing.CustomerSettings{CreditLimits: []billing.CreditLimit{}, Limits: []billing.CustomerLimit{}, LowBalanceLines: []billing.LowBalanceLine{},
			AmountDueLines: []billing.AmountDueLine{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	accounts, err := q.ListCustomerSettingsReceivables(ctx, gen.ListCustomerSettingsReceivablesParams{MerchantID: mid, CustomerIds: customers, RowLimit: int32(len(customers) * len(catalog.Currencies()))}) // #nosec G115 -- customers is at most 100 ids or one page (MaxPageLimit), times the currency registry
	if err != nil {
		return nil, err
	}
	money := moneyutil.Wire{Reg: merchant.Currencies}
	for _, a := range accounts {
		doc := out[a.CustomerID]
		if a.CreditLimit != nil {
			doc.CreditLimits = append(doc.CreditLimits, billing.CreditLimit{Currency: catalog.Currency(a.Currency), Amount: money.Amount(*a.CreditLimit, a.Currency)})
		}
		if a.DueAlertAmount != nil {
			doc.AmountDueLines = append(doc.AmountDueLines, billing.AmountDueLine{Currency: catalog.Currency(a.Currency), Amount: money.Ptr(a.DueAlertAmount, a.Currency)})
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
		var grace *int
		if account.DelinquencyGraceDays != nil {
			grace = new(int(*account.DelinquencyGraceDays))
		}
		doc.UsageBilling = append(doc.UsageBilling, billing.UsageBillingAccount{Currency: catalog.Currency(account.Currency), BillingAnchor: account.UsageBillingAnchor,
			NextBillAt: account.UsageNextBillAt, MinimumInvoiceAmount: money.Ptr(account.UsageMinimumInvoiceAmount, account.Currency),
			CollectionThreshold: money.Ptr(account.UsageCollectionThreshold, account.Currency), DelinquencyGraceDays: grace,
			DelinquencyFloor: money.Ptr(account.DelinquencyFloor, account.Currency)})
		out[account.CustomerID] = doc
	}
	suspended, err := q.ListCustomersUsageSuspension(ctx, gen.ListCustomersUsageSuspensionParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, r := range suspended {
		doc := out[r.CustomerID]
		doc.UsageSuspension = &billing.UsageSuspension{SuspendedAt: r.SuspendedAt.UTC(), Reason: r.Reason}
		out[r.CustomerID] = doc
	}
	limits, err := q.ListCustomerLimits(ctx, gen.ListCustomerLimitsParams{MerchantID: mid, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, r := range limits {
		var amounts map[string]int64
		if err := models.FromJSONB(r.Limits, &amounts, "limits"); err != nil {
			return nil, err
		}
		doc := out[r.CustomerID]
		for _, key := range slices.Sorted(maps.Keys(amounts)) {
			limit, ok := merchant.LimitOf(key)
			if !ok {
				continue
			}
			doc.Limits = append(doc.Limits, billing.CustomerLimit{Key: key, Amount: limit.Written(amounts[key])})
		}
		out[r.CustomerID] = doc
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
		for _, code := range slices.Sorted(maps.Keys(amounts)) {
			amount := money.Amount(amounts[code], code)
			doc.LowBalanceLines = append(doc.LowBalanceLines, billing.LowBalanceLine{Currency: catalog.Currency(code), Amount: &amount})
		}
		out[l.CustomerID] = doc
	}
	if money.Err != nil {
		return nil, money.Err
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

func fieldValue[T any](f catalog.Field[T]) *T {
	if !f.Set || f.Null {
		return nil
	}
	return &f.Value
}

func graceDays(f catalog.Field[int]) *int32 {
	if !f.Set || f.Null {
		return nil
	}
	return new(int32(f.Value)) // #nosec G115 -- validated 0 to maxCustomerGraceDays
}

// trustChanges are the fields of a customer's terms a trust system owns
// that moved from before to after: credit limits and collection terms by
// currency, in native units as the history records them, limits by key and
// the usage suspension.
func trustChanges(before, after billing.CustomerSettings) (map[string]history.FieldChange, error) {
	sides := func(s billing.CustomerSettings) (map[string]any, error) {
		out := map[string]any{}
		native := func(at string, code catalog.Currency, d catalog.Decimal) error {
			n, err := moneyutil.ParseMoney(string(code), d)
			out[at] = strconv.FormatInt(n, 10)
			return err
		}
		for _, l := range s.CreditLimits {
			if err := native("credit_limits."+string(l.Currency), l.Currency, l.Amount); err != nil {
				return nil, err
			}
		}
		for _, a := range s.UsageBilling {
			at := "usage_billing." + string(a.Currency) + "."
			if a.CollectionThreshold != nil {
				if err := native(at+"collection_threshold", a.Currency, *a.CollectionThreshold); err != nil {
					return nil, err
				}
			}
			if a.DelinquencyGraceDays != nil {
				out[at+"delinquency_grace_days"] = *a.DelinquencyGraceDays
			}
			if a.DelinquencyFloor != nil {
				if err := native(at+"delinquency_floor", a.Currency, *a.DelinquencyFloor); err != nil {
					return nil, err
				}
			}
		}
		for _, l := range s.Limits {
			out["limits."+l.Key] = string(l.Amount)
		}
		if s.UsageSuspension != nil {
			out["usage_suspension"] = s.UsageSuspension.Reason
		}
		return out, nil
	}
	was, err := sides(before)
	if err != nil {
		return nil, err
	}
	is, err := sides(after)
	if err != nil {
		return nil, err
	}
	fields := map[string]history.FieldChange{}
	for _, name := range slices.Sorted(maps.Keys(was)) {
		if is[name] != was[name] {
			fields[name] = history.FieldChange{Before: mustRaw(was[name]), After: rawOrNil(is, name)}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(is)) {
		if _, had := was[name]; !had {
			fields[name] = history.FieldChange{After: mustRaw(is[name])}
		}
	}
	return fields, nil
}

func rawOrNil(m map[string]any, name string) json.RawMessage {
	v, ok := m[name]
	if !ok {
		return nil
	}
	return mustRaw(v)
}

func mustRaw(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}
