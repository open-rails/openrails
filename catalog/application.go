package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
)

const (
	// ApplicationSchemaVersion is the document format version an Application
	// declares in schema_version.
	ApplicationSchemaVersion = 1
	// MaxApplicationBytes and MaxApplicationItems bound one document.
	MaxApplicationBytes = 1 << 20
	MaxApplicationItems = 2000
)

// Field distinguishes an omitted update from a value or an explicit null.
// The enclosing declaration uses omitzero so absence survives a Client roundtrip.
type Field[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// Value is a Field set to v.
func Value[T any](v T) Field[T] { return Field[T]{Set: true, Value: v} }

// Null is a Field set to null: it clears the value.
func Null[T any]() Field[T] { return Field[T]{Set: true, Null: true} }

// IsZero reports an omitted field (json omitzero).
func (f Field[T]) IsZero() bool { return !f.Set }
func (f Field[T]) validateField() error {
	if !f.Set && f.Null || (!f.Set || f.Null) && !reflect.ValueOf(&f.Value).Elem().IsZero() {
		return fmt.Errorf("omitted or null field cannot carry a hidden value")
	}
	return nil
}

// MarshalJSON writes the value, or null for an omitted or null field.
func (f Field[T]) MarshalJSON() ([]byte, error) {
	if err := f.validateField(); err != nil {
		return nil, err
	}
	if !f.Set || f.Null {
		return []byte("null"), nil
	}
	return json.Marshal(f.Value)
}

// UnmarshalJSON sets the field; null sets it to null. Unknown fields inside
// the value are refused.
func (f *Field[T]) UnmarshalJSON(raw []byte) error {
	*f = Field[T]{Set: true}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		f.Null = true
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&f.Value)
}

// Application is a merchant's whole catalog, as a file declares it.
// Products, prices, meters and allowances are maps keyed by their key. Applying
// it makes each declared object match its declaration, whole (an omitted
// field is its default), and archives the products and price keys it does
// not declare. Its canonical content hash identifies it in the receipt and
// history.
type Application struct {
	SchemaVersion int `json:"schema_version"`
	// EntitlementReplacements rename or remove a key across every product
	// granting it, before Products apply.
	EntitlementReplacements []EntitlementReplacement `json:"entitlement_replacements,omitempty"`
	// DefaultEntitlements are the boolean entitlements every customer holds,
	// product or not. None names an allowance: every customer gets an
	// allowance's amount, and its levels raise it.
	DefaultEntitlements Field[[]string]         `json:"default_entitlements,omitzero"`
	Products            map[string]ApplyProduct `json:"products,omitempty"`
	Meters              map[string]ApplyMeter   `json:"meters,omitempty"`
	// Allowances declare the metered entitlements, by key.
	Allowances map[string]ApplyAllowance `json:"allowances,omitempty"`
}

// MaxEntitlementReplacements bounds the replacements of one application.
const MaxEntitlementReplacements = 100

// EntitlementReplacement moves every product granting From to grant To
// instead; an empty To removes From. A key is not both replaced and a
// replacement in one application, and no product the application declares
// grants a key it replaces: the declaration would grant it back.
type EntitlementReplacement struct {
	From string `json:"from"`
	To   string `json:"to,omitempty"`
}

func validateReplacements(pairs []EntitlementReplacement, products map[string]ApplyProduct) error {
	if len(pairs) > MaxEntitlementReplacements {
		return fmt.Errorf("at most %d entitlement_replacements", MaxEntitlementReplacements)
	}
	from := map[string]bool{}
	to := map[string]bool{}
	for _, pair := range pairs {
		keys := []string{pair.From}
		if pair.To != "" {
			keys = append(keys, pair.To)
		}
		if _, err := syntax.NormalizeEntitlements(keys); err != nil {
			return fmt.Errorf("entitlement_replacements: %w", err)
		}
		if from[pair.From] {
			return fmt.Errorf("entitlement_replacements: duplicate from key %q", pair.From)
		}
		from[pair.From] = true
		if pair.To != "" {
			to[pair.To] = true
		}
	}
	for key := range from {
		if to[key] {
			return fmt.Errorf("entitlement_replacements: key %q is both replaced and a replacement", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(products)) {
		for _, granted := range products[key].Entitlements.Value {
			if from[granted] {
				return fmt.Errorf("product %q grants %q, which entitlement_replacements replaces: declare what the product grants after it, or drop the replacement", key, granted)
			}
		}
	}
	return nil
}

// ApplyMeter declares the meter its map key names, in OpenMeter's terms:
// ValueProperty (a key or a JSONPath such as $.usage.tokens) defaults to
// value, and Dimensions name the property each dimension reads.
type ApplyMeter struct {
	EventType     Field[string]            `json:"event_type,omitzero"`
	ValueProperty Field[string]            `json:"value_property,omitzero"`
	Aggregation   Field[Aggregation]       `json:"aggregation,omitzero"`
	Unit          Field[string]            `json:"unit,omitzero"`
	Dimensions    Field[map[string]string] `json:"dimensions,omitzero"`
}

// ApplyProduct declares the product its map key names and its prices; a
// price key it does not declare is archived.
type ApplyProduct struct {
	DisplayName Field[string] `json:"display_name,omitzero"`
	Description Field[string] `json:"description,omitzero"`
	TierGroup   Field[string] `json:"tier_group,omitzero"`
	TierRank    Field[int]    `json:"tier_rank,omitzero"`
	Archived    Field[bool]   `json:"archived,omitzero"`
	// Ownership declares the product's rule; null derives it.
	Ownership Field[Ownership] `json:"ownership,omitzero"`
	// ShippingProfile marks a shippable product and selects manual shipping rates;
	// null or omitted marks a digital/non-shippable product.
	ShippingProfile Field[string] `json:"shipping_profile,omitzero"`
	// ShippingSpec carries optional physical package dimensions and mass.
	ShippingSpec Field[ShippingSpec] `json:"shipping_spec,omitzero"`
	Entitlements Field[[]string]     `json:"entitlements,omitzero"`
	// RequiredEntitlements are the keys a customer must already hold to
	// buy the product.
	RequiredEntitlements Field[[]string]        `json:"required_entitlements,omitzero"`
	CreditGrant          Field[CreditGrantSpec] `json:"credit_grant,omitzero"`
	// Prices are OpenRails' own: it vaults the card and runs the billing.
	Prices map[string]ApplyPrice `json:"prices,omitempty"`
	// ProviderPrices are prices a provider owns and runs. A key names one
	// price of the product, ours or a provider's.
	ProviderPrices map[string]ApplyProviderPrice `json:"provider_prices,omitempty"`
}

// ApplyPrice declares the price its map key names: OpenRails vaults the card
// and bills it, on no provider's catalog. A document writes each amount in
// major units with its currency ("9.99 USD"); the declaration holds native
// units of Currency. A fixed offer declares one version. A metered offer
// declares a schedule, or one undated interval via Currency and Metered.
// ID pins a singleton declaration to one existing price.
type ApplyPrice struct {
	ID               string          `json:"id,omitempty"`
	Kind             PriceKind       `json:"kind"`
	Currency         Field[Currency] `json:"currency,omitzero"`
	Archived         Field[bool]     `json:"archived,omitzero"`
	*ApplyFixedPrice `json:"fixed,omitempty"`
	Metered          *MeteredPrice          `json:"metered,omitempty"`
	Schedule         []MeteredPriceInterval `json:"schedule,omitempty"`
}

// MeteredPriceInterval declares complete terms in a half-open window. Both
// bounds are required. A null bound leaves that side open.
type MeteredPriceInterval struct {
	EffectiveFrom  Field[time.Time] `json:"effective_from"`
	EffectiveUntil Field[time.Time] `json:"effective_until"`
	Currency       Field[Currency]  `json:"currency,omitzero"`
	Metered        *MeteredPrice    `json:"metered"`
}

func (p ApplyPrice) validateMeteredSchedule() error {
	if p.Schedule != nil && (len(p.Schedule) == 0 || p.Currency.Set || p.Archived.Set || p.ID != "" || p.Metered != nil) {
		return fmt.Errorf("schedule must be nonempty and cannot be combined with singleton price fields")
	}
	if p.Archived.Value && p.Metered == nil {
		return nil
	}
	windows := p.Schedule
	if windows == nil {
		windows = []MeteredPriceInterval{{EffectiveFrom: Null[time.Time](), EffectiveUntil: Null[time.Time](), Currency: p.Currency, Metered: p.Metered}}
	}
	for i, w := range windows {
		if err := validateApplicationFields(w); err != nil {
			return err
		}
		for _, bound := range []Field[time.Time]{w.EffectiveFrom, w.EffectiveUntil} {
			if !bound.Set || !bound.Null && (bound.Value.IsZero() || bound.Value.Nanosecond()%1000 != 0) {
				return fmt.Errorf("schedule[%d]: both bounds are required, with microsecond precision", i)
			}
		}
		if !w.EffectiveFrom.Null && !w.EffectiveUntil.Null && !w.EffectiveUntil.Value.After(w.EffectiveFrom.Value) {
			return fmt.Errorf("schedule[%d]: effective_until must be strictly after effective_from", i)
		}
		if i > 0 && (w.EffectiveFrom.Null || windows[i-1].EffectiveUntil.Null || w.EffectiveFrom.Value.Before(windows[i-1].EffectiveUntil.Value)) {
			return fmt.Errorf("schedule[%d]: windows must be ordered by start and cannot overlap", i)
		}
		if w.Metered == nil {
			return fmt.Errorf("a metered price declares its metered terms")
		}
		if err := syntax.ValidateApplicationKey(w.Metered.Meter, "meter"); err != nil {
			return err
		}
		if w.Metered.Pricing.Model != ModelDynamic && (!w.Currency.Set || w.Currency.Null || w.Currency.Value == "") {
			return fmt.Errorf("a metered price with amounts names its currency: declare the price's currency and write its amounts in it, as in \"0.001 USD\"")
		}
	}
	return nil
}

// ApplyFixedPrice declares checkout or renewal terms.
type ApplyFixedPrice struct {
	UnitAmount            Field[Decimal]        `json:"unit_amount,omitzero"`
	AccessDurationHours   Field[int]            `json:"access_duration_hours,omitzero"`
	BillingIntervalHours  Field[int]            `json:"billing_interval_hours,omitzero"`
	BillingIntervalMonths Field[int]            `json:"billing_interval_months,omitzero"`
	CustomerAmount        Field[CustomerAmount] `json:"customer_amount,omitzero"`
	Quantity              Field[Quantity]       `json:"quantity,omitzero"`
	// SellVia restricts the methods the price sells through: card (the
	// merchant's card vault and charge PSPs) and solana. Null or omitted:
	// every method the merchant has. It is not a term.
	SellVia Field[[]SellVia] `json:"sell_via,omitzero"`
}

// Validate checks the bounded syntax only; row-dependent validation happens
// inside the engine's transaction.
func (a Application) Validate() error {
	if a.SchemaVersion != ApplicationSchemaVersion {
		return fmt.Errorf("unsupported catalog application schema_version %d", a.SchemaVersion)
	}
	if err := validateReplacements(a.EntitlementReplacements, a.Products); err != nil {
		return err
	}
	count := len(a.Products) + len(a.Meters) + len(a.Allowances) + len(a.EntitlementReplacements)
	if a.DefaultEntitlements.Set {
		count++
		if a.DefaultEntitlements.Null || a.DefaultEntitlements.Value == nil {
			return fmt.Errorf("default_entitlements must be a string list, not null; use [] for none")
		}
		if _, err := syntax.NormalizeProductEntitlements(a.DefaultEntitlements.Value); err != nil {
			return fmt.Errorf("default_entitlements: %w", err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(a.Products)) {
		p := a.Products[key]
		if err := syntax.ValidateApplicationKey(key, "product"); err != nil {
			return err
		}
		if err := validateApplicationFields(p); err != nil {
			return fmt.Errorf("product %q: %w", key, err)
		}
		if p.DisplayName.Null || p.Description.Null || p.TierRank.Null || p.Archived.Null {
			return fmt.Errorf("product %q: nonnullable field is null", key)
		}
		if strings.TrimSpace(p.DisplayName.Value) == "" {
			return fmt.Errorf("product %q: display_name is required", key)
		}
		if err := p.Ownership.Value.Validate(); err != nil {
			return fmt.Errorf("product %q: %w", key, err)
		}
		if p.ShippingProfile.Set && !p.ShippingProfile.Null {
			prof := strings.TrimSpace(p.ShippingProfile.Value)
			if len(prof) > 64 {
				return fmt.Errorf("product %q: shipping_profile exceeds 64 bytes", key)
			}
		}
		if p.ShippingSpec.Set && !p.ShippingSpec.Null {
			if err := p.ShippingSpec.Value.Validate(); err != nil {
				return fmt.Errorf("product %q: %w", key, err)
			}
		}
		if p.Entitlements.Set && (p.Entitlements.Null || p.Entitlements.Value == nil) {
			return fmt.Errorf("product %q: entitlements must be a string list, not null; use [] for none", key)
		}
		if _, err := syntax.NormalizeProductEntitlements(p.Entitlements.Value); err != nil {
			return fmt.Errorf("product %q: %w", key, err)
		}
		if p.RequiredEntitlements.Set && (p.RequiredEntitlements.Null || p.RequiredEntitlements.Value == nil) {
			return fmt.Errorf("product %q: required_entitlements must be a string list, not null; use [] for none", key)
		}
		if _, err := syntax.NormalizeRequiredEntitlements(p.RequiredEntitlements.Value); err != nil {
			return fmt.Errorf("product %q: %w", key, err)
		}
		if len(p.DisplayName.Value) > 1024 || len(p.Description.Value) > 16384 {
			return fmt.Errorf("product %q: text exceeds catalog limit", key)
		}
		if grant := p.CreditGrant; grant.Set && !grant.Null {
			if err := grant.Value.validate(); err != nil {
				return fmt.Errorf("product %q: %w", key, err)
			}
		}
		count += len(p.Prices) + len(p.ProviderPrices)
		for _, priceKey := range slices.Sorted(maps.Keys(p.ProviderPrices)) {
			if err := syntax.ValidateApplicationKey(priceKey, "provider price"); err != nil {
				return fmt.Errorf("product %q: %w", key, err)
			}
			if _, ours := p.Prices[priceKey]; ours {
				return fmt.Errorf("product %q: price key %q is both a price and a provider price", key, priceKey)
			}
			pp := p.ProviderPrices[priceKey]
			if err := pp.Validate(); err != nil {
				return fmt.Errorf("provider price %q: %w", priceKey, err)
			}
			if !pp.OneOff && (pp.PlanID != "" || pp.RecurringBillingOptionID != "" || pp.BillingIntervalHours != nil) && p.Ownership.Value != "" && p.Ownership.Value != OwnershipUnique {
				return fmt.Errorf("product %q: provider price %q: recurring price requires unique ownership (got %q)", key, priceKey, p.Ownership.Value)
			}
		}
		for _, priceKey := range slices.Sorted(maps.Keys(p.Prices)) {
			price := p.Prices[priceKey]
			if err := syntax.ValidateApplicationKey(priceKey, "price"); err != nil {
				return fmt.Errorf("product %q: %w", key, err)
			}
			if err := validateApplicationFields(price); err != nil {
				return fmt.Errorf("price %q: %w", priceKey, err)
			}
			if price.Archived.Null {
				return fmt.Errorf("price %q: archived cannot be null", priceKey)
			}
			switch price.Kind {
			case PriceMetered:
				if price.ApplyFixedPrice != nil {
					return fmt.Errorf("price %q: metered price cannot have fixed terms", priceKey)
				}
				if err := price.validateMeteredSchedule(); err != nil {
					return fmt.Errorf("product %q: price %q: %w", key, priceKey, err)
				}
				count += len(price.Schedule)
				continue
			case PriceFixed:
				if price.Metered != nil || price.Schedule != nil {
					return fmt.Errorf("price %q: fixed price cannot have metered terms", priceKey)
				}
			default:
				return fmt.Errorf("price %q: kind must be fixed or metered", priceKey)
			}
			if price.ApplyFixedPrice == nil || !price.Currency.Set || !price.UnitAmount.Set {
				return fmt.Errorf("price %q: a fixed price declares its amount, as in \"9.99 USD\"", priceKey)
			}
			if err := validateApplicationFields(*price.ApplyFixedPrice); err != nil {
				return fmt.Errorf("price %q: %w", priceKey, err)
			}
			if price.Currency.Null || price.UnitAmount.Null {
				return fmt.Errorf("price %q: nonnullable field is null", priceKey)
			}
			if price.Currency.Set && !currency.IsUnitCode(string(price.Currency.Value)) {
				if _, err := currency.ForPrice(string(price.Currency.Value)); err != nil {
					return fmt.Errorf("price %q: %w", priceKey, err)
				}
			}
			if price.UnitAmount.Set {
				if !price.UnitAmount.Value.Valid() {
					return fmt.Errorf("price %q: invalid unit_amount %q", priceKey, price.UnitAmount.Value)
				}
				if price.UnitAmount.Value.Sign() < 0 {
					return fmt.Errorf("price %q: money cannot be negative", priceKey)
				}
			}
			if err := syntax.ValidateSellVia(price.SellVia.Value, SellViaCard, SellViaSolana); err != nil {
				return fmt.Errorf("price %q: %w", priceKey, err)
			}
			if price.Quantity.Set && !price.Quantity.Null {
				if err := price.Quantity.Value.Validate(); err != nil {
					return fmt.Errorf("price %q: %w", priceKey, err)
				}
			}
			if price.BillingIntervalMonths.Set && !price.BillingIntervalMonths.Null {
				if price.BillingIntervalMonths.Value < 1 || price.BillingIntervalMonths.Value > 1200 || price.BillingIntervalHours.Set && !price.BillingIntervalHours.Null {
					return fmt.Errorf("price %q: billing_interval_months must be 1 to 1200 and excludes billing_interval_hours", priceKey)
				}
			}
			for _, duration := range []Field[int]{price.BillingIntervalHours, price.AccessDurationHours} {
				if duration.Set && !duration.Null && (duration.Value <= 0 || duration.Value > syntax.MaxDurationHours) {
					return fmt.Errorf("price %q: duration must be between 1 and %d hours or null", priceKey, syntax.MaxDurationHours)
				}
			}
			isRecurring := (price.BillingIntervalMonths.Set && !price.BillingIntervalMonths.Null) || (price.BillingIntervalHours.Set && !price.BillingIntervalHours.Null)
			if isRecurring && p.Ownership.Value != "" && p.Ownership.Value != OwnershipUnique {
				return fmt.Errorf("product %q: price %q: recurring price requires unique ownership (got %q)", key, priceKey, p.Ownership.Value)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(a.Meters)) {
		if key == RatedSpendMeter {
			return fmt.Errorf("meter %q is built in", key)
		}
		if err := syntax.ValidateApplicationKey(key, "meter"); err != nil {
			return err
		}
		if err := validateApplicationFields(a.Meters[key]); err != nil {
			return fmt.Errorf("meter %q: %w", key, err)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(a.Allowances)) {
		if err := syntax.ValidateAllowanceKey(key); err != nil {
			return err
		}
		allowance := a.Allowances[key]
		if err := allowance.validate(); err != nil {
			return fmt.Errorf("allowance %q: %w", key, err)
		}
		if err := a.refuseGranted(key); err != nil {
			return err
		}
	}
	if count > MaxApplicationItems {
		return tooLarge(fmt.Sprintf("%d items", MaxApplicationItems))
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if len(raw) > MaxApplicationBytes {
		return tooLarge(fmt.Sprintf("%d bytes", MaxApplicationBytes))
	}
	return nil
}

// tooLarge refuses a document past the cap one file may hold.
func tooLarge(limit string) error {
	return fmt.Errorf("catalog application exceeds the cap of %s one file may hold: the catalog it describes is too large to apply back as one file", limit)
}

// refuseGranted refuses a list granting allowance key: entitlement lists and
// products grant boolean entitlements only.
func (a Application) refuseGranted(key string) error {
	hint := fmt.Sprintf("%q is an allowance, which no list or product grants: every customer gets its amount, and a level (entitlement:) raises it", key)
	if slices.Contains(a.DefaultEntitlements.Value, key) {
		return fmt.Errorf("default_entitlements: %s", hint)
	}
	for _, product := range slices.Sorted(maps.Keys(a.Products)) {
		if slices.Contains(a.Products[product].Entitlements.Value, key) {
			return fmt.Errorf("product %q: %s", product, hint)
		}
	}
	return nil
}

// Check every presence-aware field before hashing or executing a direct Go
// request. The operator and JSON paths must interpret identical values.
func validateApplicationFields(value any) error {
	v := reflect.ValueOf(value)
	for i := 0; i < v.NumField(); i++ {
		if f, ok := v.Field(i).Interface().(interface{ validateField() error }); ok {
			if err := f.validateField(); err != nil {
				return fmt.Errorf("%s: %w", v.Type().Field(i).Name, err)
			}
		}
	}
	return nil
}

// CanonicalDigest depends only on submitted values, never current database
// state. JSON writes map keys sorted, so declaration order never matters.
func (a Application) CanonicalDigest() ([32]byte, error) {
	if err := a.Validate(); err != nil {
		return [32]byte{}, err
	}
	products := make(map[string]ApplyProduct, len(a.Products))
	for key, p := range a.Products {
		p.Entitlements.Value = slices.Clone(p.Entitlements.Value)
		slices.Sort(p.Entitlements.Value)
		p.RequiredEntitlements.Value = slices.Clone(p.RequiredEntitlements.Value)
		slices.Sort(p.RequiredEntitlements.Value)
		products[key] = p
	}
	a.Products = products
	if len(a.Allowances) > 0 {
		allowances := make(map[string]ApplyAllowance, len(a.Allowances))
		for key, l := range a.Allowances {
			if l.UsagePeriod.Set && !l.UsagePeriod.Null {
				norm, err := l.UsagePeriod.Value.Normalized()
				if err != nil {
					return [32]byte{}, err
				}
				l.UsagePeriod.Value.Interval = norm.Interval
			}
			allowances[key] = l
		}
		a.Allowances = allowances
	}
	a.DefaultEntitlements.Value = slices.Sorted(slices.Values(a.DefaultEntitlements.Value))
	if a.DefaultEntitlements.Set && a.DefaultEntitlements.Value == nil {
		a.DefaultEntitlements.Value = []string{}
	}
	a.EntitlementReplacements = slices.Clone(a.EntitlementReplacements)
	slices.SortFunc(a.EntitlementReplacements, func(x, y EntitlementReplacement) int { return strings.Compare(x.From, y.From) })
	raw, err := json.Marshal(a)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(raw), nil
}

// SellVia is a method a price of ours sells through.
type SellVia string

const (
	// SellViaCard sells through the merchant's card vault and charge PSPs.
	SellViaCard   SellVia = "card"
	SellViaSolana SellVia = "solana"
)
