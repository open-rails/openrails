package contract

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/solana/pull"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func ValidateValues(p Profile, values []*string) error {
	if len(values) != len(p.Columns) {
		return fmt.Errorf("invalid row width for %s", p.Name)
	}
	if p.Name == "prices" {
		raw, key, revision := value(p, values, "public_id"), value(p, values, "key"), value(p, values, "revision")
		if raw == nil || key == nil || revision == nil {
			return fmt.Errorf("price lacks its canonical identity")
		}
		id, err := billing.ParsePriceID(*raw)
		if err != nil || id.IsZero() {
			return fmt.Errorf("invalid canonical price identity")
		}
		productKey, _ := url.PathUnescape(strings.SplitN(id.String(), ":", 2)[0])
		n, err := strconv.ParseInt(*revision, 10, 64)
		expected, idErr := billing.NewPriceID(productKey, *key, n+1)
		if err != nil || idErr != nil || expected != id {
			return fmt.Errorf("price identifier disagrees with its key or version")
		}
	}
	if prefix := map[string]string{"subscriptions": "terms_", "subscription_changes": "from_"}[p.Name]; prefix != "" {
		if err := validateTermsTimebase(p, values, prefix); err != nil {
			return err
		}
	}
	if p.Name == "prices" {
		publicID := value(p, values, "public_id")
		if publicID == nil {
			return fmt.Errorf("price requires its immutable public ID")
		}
		parsed, err := billing.ParsePriceID(*publicID)
		if err != nil || parsed.IsZero() {
			return fmt.Errorf("price has an invalid public ID")
		}
	}
	if p.Name == "catalog_applications" {
		var receipt struct {
			ApplicationID   *string `json:"application_id"`
			BaseRevision    *int64  `json:"base_revision"`
			AppliedRevision *int64  `json:"applied_revision"`
			Replayed        bool    `json:"replayed"`
			ProductsChanged int     `json:"products_changed"`
			PricesChanged   int     `json:"prices_changed"`
		}
		raw := value(p, values, "result")
		id := value(p, values, "application_id")
		base := value(p, values, "base_revision")
		applied := value(p, values, "applied_revision")
		digest := value(p, values, "request_sha256")
		if raw == nil || id == nil || base == nil || applied == nil || digest == nil {
			return fmt.Errorf("invalid catalog application receipt")
		}
		baseRevision, err := strconv.ParseInt(*base, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid catalog application receipt")
		}
		appliedRevision, err := strconv.ParseInt(*applied, 10, 64)
		if err != nil || json.Unmarshal([]byte(*raw), &receipt) != nil {
			return fmt.Errorf("invalid catalog application receipt")
		}
		if receipt.ApplicationID != nil && *receipt.ApplicationID != *id || receipt.BaseRevision != nil && *receipt.BaseRevision != baseRevision || receipt.AppliedRevision != nil && *receipt.AppliedRevision != appliedRevision {
			return fmt.Errorf("contradictory catalog application receipt")
		}
		if strconv.FormatInt(baseRevision, 10) != *base || strconv.FormatInt(appliedRevision, 10) != *applied || baseRevision < 0 || appliedRevision != baseRevision+1 || receipt.Replayed || receipt.ProductsChanged < 0 || receipt.PricesChanged < 0 {
			return fmt.Errorf("contradictory catalog application receipt")
		}
		if len(*digest) != 66 || !strings.HasPrefix(*digest, `\x`) {
			return fmt.Errorf("invalid catalog application digest")
		}
		if _, err := hex.DecodeString((*digest)[2:]); err != nil {
			return fmt.Errorf("invalid catalog application digest")
		}
	}
	if p.Name == "subscriptions" {
		policy, rail, binding := value(p, values, "collection_policy"), value(p, values, "rail"), value(p, values, "rail_subscription_id")
		if policy == nil || !models.CollectionPolicy(*policy).Valid() || rail == nil {
			return fmt.Errorf("subscription lacks a valid collection policy or binding")
		}
		hasBinding := binding != nil && *binding != ""
		if (*policy == "nmi_schedule") != (*rail == "nmi" && *policy != "engine") {
			return fmt.Errorf("nmi_schedule is the policy of every provider-scheduled NMI subscription")
		}
		if *policy != "engine" && !hasBinding {
			return fmt.Errorf("provider collection lacks a schedule binding")
		}
		// Engine card subscriptions have no provider schedule: its absence is
		// stored as SQL NULL. Solana still binds the on-chain subscription.
		if *policy == "engine" && !((*rail == "nmi" || *rail == "stripe") && !hasBinding || *rail == "solana" && hasBinding) {
			return fmt.Errorf("engine collection has contradictory schedule binding")
		}
	}
	// Canonical collection operations carry typed engine-encoded keys.
	// Validate the accepted customer/authority/payload and retained custody before
	// treating that one coordinate as an identity rather than arbitrary text.
	encodedKey, err := validateRetainedPayment(p, values)
	if err != nil {
		return err
	}
	if p.Name == "balance_transactions" {
		key, customer, invoice := value(p, values, "source_id"), value(p, values, "customer_id"), value(p, values, "invoice_id")
		if key != nil && intents.IsInvoiceCollectionKey(*key) {
			customerID, invoiceID := uuid.Nil, uuid.Nil
			if customer != nil {
				customerID, _ = uuid.Parse(*customer)
			}
			if invoice != nil {
				invoiceID, _ = uuid.Parse(*invoice)
			}
			encodedKey = invoiceID != uuid.Nil && intents.InvoiceCollectionKeyValid(customerID, invoiceID, *key)
			if encodedKey {
				for field, expected := range map[string]string{"source": "invoice_charge", "operation": "invoice_payment", "type": "owed_payment"} {
					if actual := value(p, values, field); actual == nil || *actual != expected {
						return fmt.Errorf("invalid encoded collection balance coordinate")
					}
				}
			}
			// Export/restore also require the exact canonical operation, attempt
			// and settlement coordinate; a hash-shaped orphan is not portable.
		}
	}

	for i, c := range p.Columns {
		if values[i] == nil {
			continue
		}
		v := *values[i]
		if c.Type == "text" {
			identifier := encodedKey && (c.Name == "idempotency_key" || p.Name == "balance_transactions" && c.Name == "source_id") ||
				p.Name == "price_psp_bindings" && c.Name == "plan_id" && solanaPlanBinding(p, values) && solanaPlanID(v)
			if !identifier && !safeText(v) {
				return fmt.Errorf("sensitive text in %s.%s", p.Name, c.Name)
			}
		}
		bad := func() error { return fmt.Errorf("unsupported or invalid value in %s.%s", p.Name, c.Name) }
		if c.Name == "currency" && strings.HasPrefix(v, "credit:") {
			return bad()
		}
		switch c.Type {
		case "uuid":
			if !uuidPattern.MatchString(v) {
				return bad()
			}
		case "bigint", "integer", "smallint":
			bits := map[string]int{"bigint": 64, "integer": 32, "smallint": 16}[c.Type]
			x, err := strconv.ParseInt(v, 10, bits)
			if err != nil || strconv.FormatInt(x, 10) != v {
				return bad()
			}
			switch p.Name + "." + c.Name {
			case "prices.access_duration_hours", "prices.billing_interval_hours", "prices.trial_duration_hours", "subscriptions.access_duration_hours_snapshot":
				if x <= 0 || x > int64(syntax.MaxDurationHours) {
					return bad()
				}
			case "prices.billing_interval_months", "invoice_lines.billing_interval_months":
				if x < 1 || x > 1200 {
					return bad()
				}
			case "subscriptions.quantity", "product_access.quantity":
				if x < 1 {
					return bad()
				}
			}
		case "numeric":
			if x, ok := new(big.Int).SetString(v, 10); !ok || x.String() != v {
				return bad()
			}
		case "boolean":
			if v != "true" && v != "false" {
				return bad()
			}
		case "timestamp with time zone", "timestamptz":
			parsed, err := time.Parse("2006-01-02 15:04:05.999999-07", v)
			if err != nil || !strings.HasSuffix(v, "+00") || parsed.Format("2006-01-02 15:04:05.999999-07") != v {
				return bad()
			}
		case "text[]":
			if !safeTextArray(v) {
				return bad()
			}
		case "jsonb":
			field := p.Name + "." + c.Name
			if p.Name == "provider_intents" && (c.Name == "payload" || c.Name == "result_evidence") {
				if typ := value(p, values, "intent_type"); typ != nil && (*typ == intents.TypeNMIPaymentMethodDelete || *typ == intents.TypeHyperSwitchMethodDelete || *typ == intents.TypePlatformMethodDelete || *typ == "nmi_sale" || *typ == "initial_membership" || *typ == intents.TypeInvoiceCollection || *typ == "manual_rebill" || *typ == subscriptions.TypeSubscriptionCollection || *typ == intents.TypeNMIRecurringConfirmation || *typ == solanaPull || *typ == solanaTierChange || *typ == intents.TypeNMIRefund || *typ == intents.TypeStripeRefund) {
					field = p.Name + "." + *typ + "." + c.Name
				}
			}
			if err := validateJSON(field, v); err != nil {
				return bad()
			}
		}
		switch p.Name + "." + c.Name {
		case "payments.status":
			if v == "pending" {
				return bad()
			}
		case "provider_intents.status":
			if v != "succeeded" && v != "failed_terminal" && v != "expired" && v != "superseded" && !(v == "pending" && unattemptedSolanaPull(p, values)) {
				return bad()
			}
		}
	}
	if p.Name == "payment_methods" {
		if raw := value(p, values, "capture"); raw != nil && *raw != "null" {
			var capture models.CardCapture
			if json.Unmarshal([]byte(*raw), &capture) != nil {
				return fmt.Errorf("invalid card capture binding")
			}
			owner, customer := uuid.Nil, uuid.Nil
			if v := value(p, values, "merchant_id"); v != nil {
				owner, _ = uuid.Parse(*v)
			}
			if v := value(p, values, "customer_id"); v != nil {
				customer, _ = uuid.Parse(*v)
			}
			status := models.CardCaptureExpired
			if capture.PaymentMethodID != uuid.Nil {
				status = models.CardCaptureSucceeded
			}
			if _, err := models.DecodeCardCapture([]byte(*raw), owner, customer, capture.PSPID, status, &capture.ExpiresAt); err != nil {
				return err
			}
		}
	}
	if p.Name == "payments" {
		invoice, session := value(p, values, "invoice_id"), value(p, values, "checkout_session_id")
		if (invoice == nil) == (session == nil) {
			return fmt.Errorf("%s requires exactly one payable", p.Name)
		}
	}
	if p.Name == "provider_intents" {
		invoice, session := value(p, values, "invoice_id"), value(p, values, "checkout_session_id")
		if invoice != nil && session != nil {
			return fmt.Errorf("a collection pays one payable")
		}
		if (invoice != nil || session != nil) && (value(p, values, "customer_id") == nil || value(p, values, "psp_id") == nil || value(p, values, "amount") == nil || value(p, values, "currency") == nil) {
			return fmt.Errorf("a collection requires its customer, PSP and terms")
		}
		if err := validatePullCollection(p, values); err != nil {
			return err
		}
	}

	if p.Name == "webhook_events" && value(p, values, "completed_at") == nil {
		return fmt.Errorf("unfinished webhook event")
	}
	if p.Name == "provider_intents" {
		typ := value(p, values, "intent_type")
		payload := value(p, values, "payload")
		if payload != nil && *payload != "null" && *payload != "{}" && (typ == nil || (*typ != intents.TypeNMIPaymentMethodDelete && *typ != intents.TypeHyperSwitchMethodDelete && *typ != intents.TypePlatformMethodDelete && *typ != intents.TypeNMIRefund && *typ != intents.TypeStripeRefund && *typ != intents.TypeInvoiceCollection && *typ != "nmi_sale" && *typ != "initial_membership" && *typ != "manual_rebill" && *typ != subscriptions.TypeSubscriptionCollection && *typ != intents.TypeNMIRecurringConfirmation && *typ != solanaPull && *typ != solanaTierChange)) {
			return fmt.Errorf("unsupported retained intent payload")
		}
		if typ != nil && (*typ == intents.TypeNMIRefund || *typ == intents.TypeStripeRefund) {
			if payload == nil {
				return fmt.Errorf("refund operation has no accepted payload")
			}
			if _, err := intents.DecodeRefundPayload(gen.BillingProviderIntent{Payload: []byte(*payload)}); err != nil {
				return fmt.Errorf("invalid accepted refund payload: %w", err)
			}
		}

	}
	return nil
}

// validateRetainedPayment also identifies an engine-generated key. A caller key or arbitrary metadata
// never reaches this exception merely by resembling a hash.
func validateRetainedPayment(p Profile, values []*string) (bool, error) {
	if p.Name != "provider_intents" {
		return false, nil
	}
	field := func(name string) string {
		if v := value(p, values, name); v != nil {
			return *v
		}
		return ""
	}
	typ := field("intent_type")
	if typ != intents.TypeNMIPaymentMethodDelete && typ != intents.TypeHyperSwitchMethodDelete && typ != intents.TypePlatformMethodDelete && typ != intents.TypeInvoiceCollection && typ != subscriptions.TypeManualRebill && typ != subscriptions.TypeSubscriptionCollection && typ != payments.TypeNMISale && typ != subscriptions.TypeInitialMembership && typ != intents.TypeNMIRecurringConfirmation && typ != solanaPull {
		return false, nil
	}
	id, _ := uuid.Parse(field("id"))
	merchant, _ := uuid.Parse(field("merchant_id"))
	row := gen.BillingProviderIntent{ID: id, MerchantID: merchant, Rail: field("rail"), IntentType: typ, Payload: []byte(field("payload")), ResultEvidence: []byte(field("result_evidence")), Status: field("status"), Origin: field("origin"), IdempotencyKey: field("idempotency_key")}
	if actor := field("actor"); actor != "" {
		row.Actor = &actor
	}
	if amount := field("amount"); amount != "" {
		parsed, err := strconv.ParseInt(amount, 10, 64)
		if err != nil {
			return false, fmt.Errorf("invalid collection amount: %w", err)
		}
		row.Amount = &parsed
	}
	if currency := field("currency"); currency != "" {
		row.Currency = &currency
	}
	for name, target := range map[string]**uuid.UUID{"psp_id": &row.PspID, "subscription_id": &row.SubscriptionID, "price_id": &row.PriceID, "custodian_id": &row.CustodianID,
		"customer_id": &row.CustomerID, "invoice_id": &row.InvoiceID, "checkout_session_id": &row.CheckoutSessionID, "payment_id": &row.PaymentID} {
		if v := value(p, values, name); v != nil {
			parsed, err := uuid.Parse(*v)
			if err != nil {
				return false, fmt.Errorf("invalid collection %s: %w", name, err)
			}
			*target = &parsed
		}
	}
	if typ == solanaPull {
		return false, pull.ValidateRetained(row)
	}
	if typ == intents.TypeNMIRecurringConfirmation {
		return false, intents.ValidateNMIRecurringConfirmationTerminal(row)
	}
	if typ == subscriptions.TypeInitialMembership {
		return false, intents.ValidateInitialMembershipTerminal(row)
	}
	if typ == intents.TypeHyperSwitchMethodDelete || typ == intents.TypePlatformMethodDelete || typ == intents.TypeNMIPaymentMethodDelete {
		_, _, err := intents.DeletedMethod(row)
		return false, err
	}
	if typ == payments.TypeNMISale {
		return false, intents.ValidateNMISaleTerminal(row)
	}
	if typ == subscriptions.TypeSubscriptionCollection {
		return true, intents.ValidateSubscriptionCollectionTerminal(row)
	}
	if typ == subscriptions.TypeManualRebill {
		if err := intents.ValidateManualRebillTerminal(row); err != nil {
			return false, fmt.Errorf("invalid accepted rebill archive: %w", err)
		}
		terms, _ := subscriptions.DecodeManualRebillPayload(row)
		return terms.Initiator == charge.InitiatorCustomer, nil
	}
	terms, err := intents.DecodeInvoiceCollectionPayload(row)
	if err != nil {
		return false, fmt.Errorf("invalid accepted collection payload: %w", err)
	}
	_, found, err := intents.LoadCollectedReceipt(row)
	if err != nil {
		return false, fmt.Errorf("invalid qualified collection receipt: %w", err)
	}
	if (row.Status == intents.StatusSucceeded) != found {
		return false, fmt.Errorf("collection terminal state and qualified receipt disagree")
	}
	return terms.Initiator == charge.InitiatorCustomer || row.Origin == string(intents.OriginAdmin) && intents.InvoiceCollectionRetryKeyValid(terms.InvoiceID, row.IdempotencyKey), nil
}

// solanaPull is solanasubs.PullType; solanaTierChange is solanasubs.ChangeType.
const (
	solanaPull       = "solana_pull"
	solanaTierChange = "solana_tier_change"
)

// unattemptedSolanaPull reports a pull scheduled ahead and never attempted:
// the one live operation an archive carries, with its subscription.
func unattemptedSolanaPull(p Profile, values []*string) bool {
	typ, attempts, evidence := value(p, values, "intent_type"), value(p, values, "attempts"), value(p, values, "result_evidence")
	return typ != nil && *typ == solanaPull && attempts != nil && *attempts == "0" && evidence == nil
}

// solanaPlanBinding reports whether a price binding is a Solana plan's: its
// configuration names the plan's owner.
func solanaPlanBinding(p Profile, values []*string) bool {
	raw := value(p, values, "configuration")
	var cfg map[string]any
	if raw == nil || json.Unmarshal([]byte(*raw), &cfg) != nil {
		return false
	}
	_, ok := cfg["merchant_address"]
	return ok
}

// Value is the row's value of the named column, nil when absent or NULL.
func (p Profile) Value(values []*string, name string) *string { return value(p, values, name) }

func value(p Profile, values []*string, name string) *string {
	for i, c := range p.Columns {
		if c.Name == name {
			return values[i]
		}
	}
	return nil
}

// validateTermsTimebase refuses terms whose anchor does not count their
// cadence to their first due: a subscription's (terms_) or those a terms
// change replaced (from_). The schema's CHECKs hold the rest.
func validateTermsTimebase(p Profile, values []*string, prefix string) error {
	due, anchor, hours, months := value(p, values, prefix+"due_at"), value(p, values, prefix+"anchor_at"), value(p, values, prefix+"cadence_hours"), value(p, values, prefix+"cadence_months")
	if due == nil || anchor == nil || hours == nil || months == nil {
		return nil
	}
	d, errDue := time.Parse("2006-01-02 15:04:05.999999-07", *due)
	a, errAnchor := time.Parse("2006-01-02 15:04:05.999999-07", *anchor)
	h, errHours := strconv.Atoi(*hours)
	m, errMonths := strconv.Atoi(*months)
	if errDue != nil || errAnchor != nil || errHours != nil || errMonths != nil || observed.ValidTimebase(a, d, h, m) != nil {
		return fmt.Errorf("terms anchor contradicts their first due")
	}
	return nil
}
