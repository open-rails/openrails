package merchantarchive

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

// rowChecks hold a row of their table to what its writers write, in both
// directions, where the schema's CHECKs stop: what the engine would read
// otherwise and act on.
var rowChecks = map[string]func(row) error{
	"payment_methods":      checkCapture,
	"subscriptions":        checkSubscription,
	"subscription_changes": func(r row) error { return checkTimebase(r, "from_") },
	"prices":               checkPrice,
}

// checkCapture: a card capture moves only once it ended, and only its
// nonsecret binding, as the purchase service's own decoder reads one. An open
// capture holds the SDK authorization, sealed for this deployment alone. Its
// keys were held to their exact spelling first (columnShapes): the decoder
// matches them in any case and keeps a duplicate's last.
func checkCapture(r row) error {
	raw := r.value("capture")
	if raw == nil {
		return nil
	}
	refused := errors.New("payment_methods.capture is an open card capture, or no capture")
	var capture models.CardCapture
	if json.Unmarshal([]byte(*raw), &capture) != nil {
		return refused
	}
	merchant, _ := uuid.Parse(r.text("merchant_id"))
	customer, _ := uuid.Parse(r.text("customer_id"))
	status := models.CardCaptureExpired
	if capture.PaymentMethodID != uuid.Nil {
		status = models.CardCaptureSucceeded
	}
	if _, err := models.DecodeCardCapture([]byte(*raw), merchant, customer, capture.PSPID, status, &capture.ExpiresAt); err != nil {
		return refused
	}
	return nil
}

// checkSubscription: a provider's schedule, and an engine Solana subscription's
// chain account, is named by its binding (the CHECKs hold the rest of the
// policy), and its terms' anchor counts their cadence to their first due.
func checkSubscription(r row) error {
	policy, bound := r.text("collection_policy"), r.value("rail_subscription_id") != nil
	if !bound && (policy != string(models.CollectionPolicyEngine) || r.text("rail") == string(models.RailSolana)) {
		return errors.New("subscriptions: a schedule without its binding")
	}
	return checkTimebase(r, "terms_")
}

// checkTimebase refuses terms whose anchor does not count their cadence to
// their first due: a subscription's (terms_) or those a change replaced
// (from_). The CHECKs hold their presence and order.
func checkTimebase(r row, prefix string) error {
	due, anchor, hours, months := r.value(prefix+"due_at"), r.value(prefix+"anchor_at"), r.value(prefix+"cadence_hours"), r.value(prefix+"cadence_months")
	if due == nil || anchor == nil || hours == nil || months == nil {
		return nil
	}
	d, errDue := time.Parse(pgInstant, *due)
	a, errAnchor := time.Parse(pgInstant, *anchor)
	h, errHours := strconv.Atoi(*hours)
	m, errMonths := strconv.Atoi(*months)
	if errDue != nil || errAnchor != nil || errHours != nil || errMonths != nil || observed.ValidTimebase(a, d, h, m) != nil {
		return errors.New(r.table.Name + ": terms whose anchor contradicts their first due")
	}
	return nil
}

// checkPrice: a price's public id, the one a host resolves, is its product's
// key, its key and its revision as catalogrev writes them.
func checkPrice(r row) error {
	id := r.text("public_id")
	revision, errRevision := strconv.ParseInt(r.text("revision"), 10, 64)
	product, errProduct := url.PathUnescape(strings.SplitN(id, ":", 2)[0])
	if _, err := billing.ParsePriceID(id); err != nil || id == "" || errRevision != nil || errProduct != nil || catalogrev.PriceID(product, r.text("key"), revision) != id {
		return errors.New("prices.public_id disagrees with its key or revision")
	}
	return nil
}
