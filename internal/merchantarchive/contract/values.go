package contract

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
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
	if p.Name == "provider_bills" || p.Name == "provider_schedules" {
		if err := validateProviderBillValues(p, values); err != nil {
			return err
		}
	}
	if p.Name == "payments" {
		invoice := value(p, values, "invoice_id")
		if invoice == nil || strings.TrimSpace(*invoice) == "" {
			return fmt.Errorf("payments without invoice identity are incompatible with this archive contract; historical invoices are not reconstructed")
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
	if p.Name == "payments" {
		if raw := value(p, values, "credit_grant_snapshot"); raw != nil && *raw != "null" {
			var benefit models.CreditGrantSnapshot
			currency := value(p, values, "currency")
			status := value(p, values, "status")
			if json.Unmarshal([]byte(*raw), &benefit) != nil || benefit.Validate() != nil || currency == nil || benefit.Currency != *currency || status != nil && *status == "succeeded" && benefit.StartsAt.IsZero() {
				return fmt.Errorf("invalid purchased credit payment snapshot")
			}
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
	if p.Name == "ledger_transfers" {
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
			if encodedKey && p.Name == "ledger_transfers" {
				for field, expected := range map[string]string{"source": "invoice_charge", "operation": "invoice_payment", "transfer_type": "owed_payment"} {
					if actual := value(p, values, field); actual == nil || *actual != expected {
						return fmt.Errorf("invalid encoded collection ledger coordinate")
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
			identifier := encodedKey && (c.Name == "idempotency_key" || p.Name == "ledger_transfers" && c.Name == "source_id") ||
				p.Name == "price_psp_bindings" && c.Name == "plan_id" && solanaPlanBinding(p, values) && solanaPlanID(v)
			if !identifier && !safeText(v) {
				return fmt.Errorf("sensitive text in %s.%s", p.Name, c.Name)
			}
		}
		// The settlement trigger derives this key from the payment row, and the
		// archive restores it verbatim, so it must still name its own payment on
		// its own event. This is a coordinate check, not a card exemption: the
		// card scan above runs on it like on any other text.
		if p.Name == "host_outbox" && c.Name == "dedupe_key" {
			event := value(p, values, "event_type")
			settlement := event != nil && *event == "payment.settled"
			if settlement || strings.HasPrefix(v, "payment:") {
				payment := value(p, values, "payment_id")
				if !settlement || payment == nil || !uuidPattern.MatchString(*payment) || v != "payment:"+*payment {
					return fmt.Errorf("invalid payment settlement dedupe key")
				}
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
			case "prices.access_duration_hours", "prices.billing_interval_hours", "prices.trial_duration_hours", "subscriptions.access_duration_hours_snapshot", "subscriptions.provider_interval_hours":
				if x <= 0 || x > int64(syntax.MaxDurationHours) {
					return bad()
				}
			case "prices.billing_interval_months", "invoice_lines.billing_interval_months", "subscriptions.provider_interval_months":
				if x < 1 || x > 1200 {
					return bad()
				}
			case "subscriptions.quantity", "payments.quantity", "grants.quantity", "product_access.quantity":
				if x < 1 {
					return bad()
				}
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
				if typ := value(p, values, "intent_type"); typ != nil && (*typ == intents.TypeNMIPaymentMethodDelete || *typ == intents.TypeHyperSwitchMethodDelete || *typ == intents.TypePlatformMethodDelete || *typ == "nmi_sale" || *typ == "initial_membership" || *typ == intents.TypeInvoiceCollection || *typ == "manual_rebill" || *typ == subscriptions.TypeSubscriptionCollection || *typ == intents.TypeNMIRecurringConfirmation || *typ == solanaTierChange) {
					field = p.Name + "." + *typ + "." + c.Name
				} else if typ != nil && *typ == solanaPull && c.Name == "payload" {
					field = p.Name + "." + solanaPull + ".payload"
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
		case "invoice_attempts.status":
			if v != "succeeded" && v != "failed" && v != "expired" && v != "canceled" {
				return bad()
			}
		case "provider_intents.status":
			if v != "succeeded" && v != "failed_terminal" && v != "expired" && v != "superseded" && !(v == "pending" && unattemptedSolanaPull(p, values)) {
				return bad()
			}
		case "maintenance_runs.kind":
			if v != "prune" && v != "approval" && v != "merchant_purge" {
				return bad()
			}
		case "maintenance_runs.status":
			if v == "running" {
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
			status := models.InvoiceAttemptStatusExpired
			if capture.PaymentMethodID != uuid.Nil {
				status = models.InvoiceAttemptStatusSucceeded
			}
			if _, err := models.DecodeCardCapture([]byte(*raw), owner, customer, capture.PSPID, status, &capture.ExpiresAt); err != nil {
				return err
			}
		}
	}
	if p.Name == "invoice_attempts" {
		if id := value(p, values, "invoice_id"); id == nil || !uuidPattern.MatchString(*id) {
			return fmt.Errorf("invoice attempt requires its invoice")
		}
		if value(p, values, "amount") == nil || value(p, values, "currency") == nil {
			return fmt.Errorf("invoice attempt requires its monetary terms")
		}
	}

	if p.Name == "webhook_events" && value(p, values, "completed_at") == nil {
		return fmt.Errorf("unfinished webhook event")
	}
	if p.Name == "provider_intents" {
		typ := value(p, values, "intent_type")
		payload := value(p, values, "payload")
		if payload != nil && *payload != "null" && *payload != "{}" && (typ == nil || (*typ != intents.TypeNMIPaymentMethodDelete && *typ != intents.TypeHyperSwitchMethodDelete && *typ != intents.TypePlatformMethodDelete && *typ != "nmi_refund" && *typ != "stripe_refund" && *typ != intents.TypeInvoiceCollection && *typ != "nmi_sale" && *typ != "initial_membership" && *typ != "manual_rebill" && *typ != subscriptions.TypeSubscriptionCollection && *typ != intents.TypeNMIRecurringConfirmation && *typ != solanaPull && *typ != solanaTierChange)) {
			return fmt.Errorf("unsupported retained intent payload")
		}
		if typ != nil && (*typ == "nmi_refund" || *typ == "stripe_refund") {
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
	if typ != intents.TypeNMIPaymentMethodDelete && typ != intents.TypeHyperSwitchMethodDelete && typ != intents.TypePlatformMethodDelete && typ != intents.TypeInvoiceCollection && typ != subscriptions.TypeManualRebill && typ != subscriptions.TypeSubscriptionCollection && typ != payments.TypeNMISale && typ != subscriptions.TypeInitialMembership && typ != intents.TypeNMIRecurringConfirmation {
		return false, nil
	}
	id, _ := uuid.Parse(field("id"))
	merchant, _ := uuid.Parse(field("merchant_id"))
	row := gen.BillingProviderIntent{ID: id, MerchantID: merchant, Rail: field("rail"), IntentType: typ, Payload: []byte(field("payload")), ResultEvidence: []byte(field("result_evidence")), Status: field("status"), Origin: field("origin"), IdempotencyKey: field("idempotency_key")}
	if actor := field("actor"); actor != "" {
		row.Actor = &actor
	}
	for name, target := range map[string]**uuid.UUID{"psp_id": &row.PspID, "subscription_id": &row.SubscriptionID, "price_id": &row.PriceID, "custodian_id": &row.CustodianID} {
		if v := value(p, values, name); v != nil {
			parsed, err := uuid.Parse(*v)
			if err != nil {
				return false, fmt.Errorf("invalid collection %s: %w", name, err)
			}
			*target = &parsed
		}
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
