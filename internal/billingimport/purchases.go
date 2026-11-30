package billingimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/grants"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

type (
	DeclaredPurchase    = billing.DeclaredPurchase
	DeclaredInvoiceLine = billing.DeclaredInvoiceLine
	DeclaredSettlement  = billing.DeclaredSettlement
)

// FindingPurchaseRefused is a declared purchase the import refused: its facts
// do not add up to a settled sale it can record.
const FindingPurchaseRefused = "life.import.purchase_refused"

// FindingPurchaseAmountUnknown is an imported sale whose amount its source did
// not record: its access is granted and no money is: revenue and cash leave
// it out until a later book states the amount.
const FindingPurchaseAmountUnknown = "life.import.purchase_amount_unknown"

// purchaseSource is a declared purchase's bill identity, keyed by its source id.
const purchaseSource = "import_purchase"

const (
	maxPurchaseLines    = 100
	maxPurchaseEvidence = 64 << 10
)

// plannedPurchase is a declared purchase whose facts add up. unpriced: its
// source did not record the amount.
type plannedPurchase struct {
	decl       DeclaredPurchase
	psp        uuid.UUID
	currency   string
	amount     int64
	unpriced   bool
	listAmount int64
	lines      []plannedLine
}

// plannedLine is one line as sold. price is nil when its source recorded
// none: the line names its product only.
type plannedLine struct {
	price       *gen.BillingPrice
	product     gen.BillingProduct
	quantity    *int
	unit        int64
	amount      int64
	description string
	accessEnds  *time.Time
}

// providerTransactionID: NMI and CCBill issue digits-only transaction ids, so
// anything else (a host's synthetic id) is not the provider's record.
func providerTransactionID(rail, id string) bool {
	switch strings.ToLower(strings.TrimSpace(rail)) {
	case string(models.RailNMI), string(models.RailCCBill):
	default:
		return strings.TrimSpace(id) == id && id != ""
	}
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// planPurchases checks the book's purchases inside its transaction. Every
// purchase names its PSP like any provider row (one that cannot refuses the
// import); one whose facts do not add up is refused on its own, with a finding.
func planPurchases(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, psps *pspResolver, declared []DeclaredPurchase, asOf time.Time, res *Result) ([]plannedPurchase, error) {
	var out []plannedPurchase
	sources, transactions := map[string]bool{}, map[string]bool{}
	for i, p := range declared {
		if strings.TrimSpace(p.SourceID) == "" {
			return nil, apperr.Invalidf("declared purchase %d has no source_id", i).WithParam("purchases")
		}
		psp, err := psps.resolve(p.PSP, string(p.Rail), fmt.Sprintf("purchase %s", p.SourceID))
		if err != nil {
			return nil, err
		}
		refuse := func(reason string) error {
			return refusePurchase(ctx, q, merchantID, psp, p, reason, res)
		}
		plan, reason, err := planPurchase(ctx, q, merchantID, psp, p, asOf)
		if err != nil {
			return nil, err
		}
		key := psp.String() + "\x1f" + p.TransactionID
		switch {
		case sources[p.SourceID]:
			reason = "duplicate source_id in batch"
		case reason == "" && transactions[key]:
			reason = "duplicate transaction_id in batch"
		}
		sources[p.SourceID], transactions[key] = true, true
		if reason != "" {
			if err := refuse(reason); err != nil {
				return nil, err
			}
			continue
		}
		if err := db.EnsureCustomerRowQ(ctx, q, merchantID, p.Customer.UUID()); err != nil {
			return nil, fmt.Errorf("ensure customer %s: %w", p.Customer, err)
		}
		out = append(out, plan)
	}
	return out, nil
}

// planPurchase returns why a purchase cannot be recorded, or its plan.
func planPurchase(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, p DeclaredPurchase, asOf time.Time) (plannedPurchase, string, error) {
	plan := plannedPurchase{decl: p, psp: psp, currency: moneyutil.NormalizeCurrency(string(p.Currency))}
	switch {
	case p.Customer.IsZero():
		return plan, "customer is required", nil
	case strings.TrimSpace(p.TransactionID) == "":
		return plan, "transaction_id is required", nil
	case !providerTransactionID(string(p.Rail), p.TransactionID):
		return plan, string("transaction_id is not a " + p.Rail + " transaction id"), nil
	case moneyutil.RequireFiatCurrency(plan.currency) != nil:
		return plan, "the sale is in no fiat currency: a token quantity is no amount; omit amount when the source recorded none", nil
	case p.Amount != nil && *p.Amount <= 0:
		return plan, "amount must be positive; omit it when the source recorded none", nil
	case p.PaidAt.IsZero() || p.PaidAt.After(asOf):
		return plan, "paid_at is required and cannot be after as_of", nil
	case len(p.Lines) == 0 || len(p.Lines) > maxPurchaseLines:
		return plan, fmt.Sprintf("a purchase has between 1 and %d lines", maxPurchaseLines), nil
	case len(p.Evidence) > maxPurchaseEvidence:
		return plan, "evidence exceeds 64 KiB", nil
	case p.Settlement != nil && (strings.TrimSpace(p.Settlement.Asset) == "" || !digits(p.Settlement.Quantity)):
		return plan, "settlement requires its asset and its quantity in base units", nil
	}
	plan.unpriced = p.Amount == nil
	if !plan.unpriced {
		plan.amount = *p.Amount
		if _, err := moneyutil.NativeToRailMinorExact(plan.currency, plan.amount); err != nil {
			return plan, "amount: " + err.Error(), nil
		}
	}
	var total int64
	for i, l := range p.Lines {
		switch {
		case plan.unpriced && l.UnitAmount != nil:
			return plan, fmt.Sprintf("line %d: a sale of unknown amount states no unit_amount", i), nil
		case !plan.unpriced && l.UnitAmount == nil:
			return plan, fmt.Sprintf("line %d: unit_amount is required with amount", i), nil
		}
		var unit int64
		if l.UnitAmount != nil {
			unit = *l.UnitAmount
		}
		price, product, reason, err := linePrice(ctx, q, merchantID, l)
		if err != nil || reason != "" {
			if reason != "" {
				reason = fmt.Sprintf("line %d: %s", i, reason)
			}
			return plan, reason, err
		}
		seats := int64(1)
		if l.Quantity != nil {
			if *l.Quantity < 1 || *l.Quantity > math.MaxInt32 {
				return plan, fmt.Sprintf("line %d: quantity must be positive", i), nil
			}
			seats = int64(*l.Quantity)
		}
		switch {
		case price != nil && price.Currency != plan.currency:
			return plan, fmt.Sprintf("line %d: price %s is in %s, not %s", i, l.Price, price.Currency, plan.currency), nil
		case unit < 0 || unit > math.MaxInt64/seats:
			return plan, fmt.Sprintf("line %d: unit_amount is out of range", i), nil
		case l.AccessEndsAt != nil && !l.AccessEndsAt.After(p.PaidAt):
			return plan, fmt.Sprintf("line %d: access_ends_at must be after paid_at", i), nil
		}
		amount := unit * seats
		next, paid := mulAdd(total, unit, seats)
		// A line sold at no recorded price lists at what it took.
		list, listed := mulAdd(plan.listAmount, unit, seats)
		if price != nil {
			list, listed = mulAdd(plan.listAmount, price.Amount, seats)
		}
		if !paid || !listed {
			return plan, fmt.Sprintf("line %d: the line total overflows", i), nil
		}
		total, plan.listAmount = next, list
		description := strings.TrimSpace(l.Description)
		plan.lines = append(plan.lines, plannedLine{price: price, product: product, quantity: l.Quantity, unit: unit, amount: amount, description: description, accessEnds: l.AccessEndsAt})
	}
	if !plan.unpriced && total != plan.amount {
		return plan, fmt.Sprintf("amount %s differs from the line total %s", moneyutil.FormatAmount(plan.amount, plan.currency), moneyutil.FormatAmount(total, plan.currency)), nil
	}
	return plan, "", nil
}

// linePrice is the price a line was sold at and the product it sold, or why
// they cannot be read. A line its source recorded no price for names its
// product: price is then nil.
func linePrice(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, l DeclaredInvoiceLine) (*gen.BillingPrice, gen.BillingProduct, string, error) {
	switch {
	case !l.Price.IsZero() && !l.Product.IsZero():
		return nil, gen.BillingProduct{}, "set price or product, not both: a price names its product", nil
	case l.Price.IsZero() && l.Product.IsZero():
		return nil, gen.BillingProduct{}, "a line names its price, or the product sold when the source recorded no price", nil
	}
	if l.Price.IsZero() {
		product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: l.Product.UUID()})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, product, fmt.Sprintf("product %s not found", l.Product), nil
		}
		return nil, product, "", err
	}
	priceID, err := q.LookupPriceStorageID(ctx, gen.LookupPriceStorageIDParams{MerchantID: merchantID, PublicID: l.Price.String()})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, gen.BillingProduct{}, fmt.Sprintf("price %s not found", l.Price), nil
	} else if err != nil {
		return nil, gen.BillingProduct{}, "", err
	}
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchantID, ID: priceID})
	if err != nil {
		return nil, gen.BillingProduct{}, "", err
	}
	product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: price.ProductID})
	return &price, product, "", err
}

// mulAdd is sum + a*b for nonnegative operands, false when it leaves int64.
func mulAdd(sum, a, b int64) (int64, bool) {
	if sum < 0 || a < 0 || b < 0 || b != 0 && a > math.MaxInt64/b {
		return 0, false
	}
	if p := a * b; sum <= math.MaxInt64-p {
		return sum + p, true
	}
	return 0, false
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// refusePurchase reports a refused purchase and keeps it as a finding.
func refusePurchase(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, p DeclaredPurchase, reason string, res *Result) error {
	res.Blocked = append(res.Blocked, p.SourceID)
	res.Reasons[p.SourceID] = reason
	evidence, _ := json.Marshal(map[string]any{"source_id": p.SourceID, "psp_id": billing.PSPID(psp).String(), "transaction_id": p.TransactionID, "reason": reason})
	action := "Declared purchase " + p.SourceID + " was not recorded (" + reason + "). Fix the declared facts and import it again."
	_, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID,
		FindingType: FindingPurchaseRefused, SubjectKey: "purchase:" + p.SourceID, Severity: "high", Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence})
	return err
}

// recordPurchases records each planned purchase in its own transaction: a
// complete engine-owned invoice with frozen lines, its succeeded rail payment
// and the access its lines grant; a sale of unknown amount, its record and
// access alone. No provider is called.
func recordPurchases(ctx context.Context, database *db.DB, merchantID uuid.UUID, plans []plannedPurchase, now time.Time, res *Result) error {
	for _, p := range plans {
		created := false
		err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			var err error
			if p.unpriced {
				created, err = recordUnpricedPurchase(ctx, database.NewWithPgxTx(tx), merchantID, p, now)
			} else {
				created, err = recordPurchase(ctx, database.NewWithPgxTx(tx), merchantID, p, now)
			}
			return err
		})
		switch {
		case errors.Is(err, observed.ErrConflict):
			if err := refusePurchase(ctx, database.Gen(ctx), merchantID, p.psp, p.decl,
				"conflicts with a purchase already recorded under this source_id or transaction_id", res); err != nil {
				return err
			}
		case err != nil:
			return fmt.Errorf("record purchase %s: %w", p.decl.SourceID, err)
		case created:
			res.Imported = append(res.Imported, p.decl.SourceID)
		default:
			res.Skipped = append(res.Skipped, p.decl.SourceID)
		}
	}
	return nil
}

func recordPurchase(ctx context.Context, d *db.DB, merchantID uuid.UUID, p plannedPurchase, now time.Time) (bool, error) {
	q := d.Gen(ctx)
	unpriced, err := q.GetUnpricedPurchase(ctx, gen.GetUnpricedPurchaseParams{MerchantID: merchantID, SourceID: p.decl.SourceID, PspID: p.psp, TransactionID: p.decl.TransactionID})
	switch {
	case db.IsNotFound(err):
	case err != nil:
		return false, err
	case unpriced.SourceID != p.decl.SourceID || unpriced.TransactionID != p.decl.TransactionID || unpriced.PspID != p.psp || unpriced.CustomerID != p.decl.Customer.UUID():
		return false, observed.ErrConflict
	}
	// A replay keeps the accepted lines' frozen names.
	var accepted observed.Bill
	if prior, err := q.GetProviderBill(ctx, gen.GetProviderBillParams{MerchantID: merchantID, PspID: p.psp, SourceKind: purchaseSource, SourceKey: p.decl.SourceID}); err == nil {
		if err := json.Unmarshal(prior.Snapshot, &accepted); err != nil {
			return false, err
		}
	} else if !db.IsNotFound(err) {
		return false, err
	}
	lines := make([]observed.Line, len(p.lines))
	start := p.decl.PaidAt.UTC().Truncate(time.Microsecond)
	for i, l := range p.lines {
		description := l.description
		if description == "" {
			description = strings.TrimSpace(l.product.DisplayName)
			if i < len(accepted.Lines) && accepted.Lines[i].ProductID != nil && *accepted.Lines[i].ProductID == l.product.ID {
				description = accepted.Lines[i].Description
			}
			if description == "" {
				description = "Purchase"
				if l.price != nil {
					description += " " + l.price.PublicID
				}
			}
		}
		product := l.product.ID
		line := observed.Line{ProductID: &product, Description: description, Quantity: l.quantity, UnitAmount: l.unit, Amount: l.amount}
		if l.price != nil {
			line.PriceID, line.AccessDurationHours = &l.price.ID, models.DerefIntPtr(l.price.AccessDurationHours)
		} else if w := lineWindow(l, start); w.End != nil {
			// The service sold is the window its source recorded.
			hours := int(math.Ceil(w.End.Sub(start).Hours()))
			line.AccessDurationHours = &hours
		}
		lines[i] = line
	}
	metadata := map[string]any{"import_source_id": p.decl.SourceID}
	if s := p.decl.Settlement; s != nil {
		metadata["settlement"] = s
	}
	if len(p.decl.Evidence) > 0 {
		metadata["evidence"] = p.decl.Evidence
	}
	result, err := observed.Record(ctx, d, observed.Bill{PSPID: p.psp, CustomerID: p.decl.Customer.UUID(), Owner: observed.OwnerEngine, Kind: "purchase",
		SourceKind: purchaseSource, SourceKey: p.decl.SourceID, ProviderReference: p.decl.TransactionID, Currency: p.currency, Total: p.amount, Lines: lines,
		Payment: &models.Payment{CustomerID: p.decl.Customer.UUID(), Channel: models.ChannelRail, Rail: models.Rail(strings.ToLower(strings.TrimSpace(string(p.decl.Rail)))),
			TransactionID: p.decl.TransactionID, Amount: p.amount, ListAmount: p.listAmount, Currency: p.currency, Status: payments.PaymentStatusSucceededValue,
			MoneyMovement: models.MoneyMovementRail, PurchasedAt: p.decl.PaidAt.UTC(), CreatedAt: now, Metadata: metadata},
		Settled: true, SettlementSource: "cash"}, now)
	if err != nil {
		return false, err
	}
	if err := grantPurchaseAccess(ctx, q, merchantID, p, result.Payment.ID); err != nil {
		return false, err
	}
	// A sale an earlier book declared without its amount: the payment is its
	// record now, and its access is the purchase's.
	if unpriced.PaymentID == nil && unpriced.ID != uuid.Nil {
		if err := priceUnpricedPurchase(ctx, q, merchantID, p, unpriced, result.Payment.ID, now); err != nil {
			return false, err
		}
	}
	// A timed line's revenue is recognised over the access it was granted.
	return result.Created, books.ApplyInvoice(ctx, d, result.Invoice.ID, nil)
}

// unpricedLine is one line of a sale of unknown amount, as kept; PriceID is
// nil on a line its source recorded no price for.
type unpricedLine struct {
	PriceID      *uuid.UUID `json:"price_id,omitempty"`
	ProductID    uuid.UUID  `json:"product_id"`
	Quantity     *int       `json:"quantity,omitempty"`
	Description  string     `json:"description,omitempty"`
	AccessEndsAt *time.Time `json:"access_ends_at,omitempty"`
}

// recordUnpricedPurchase records a sale whose amount its source did not
// record: the sale and the access its lines grant (an import grant per
// product), with a finding. No invoice, payment or ledger entry: money is
// never invented. A sale already recorded with its amount is left as it is.
func recordUnpricedPurchase(ctx context.Context, d *db.DB, merchantID uuid.UUID, p plannedPurchase, now time.Time) (bool, error) {
	q := d.Gen(ctx)
	if _, err := q.GetProviderBill(ctx, gen.GetProviderBillParams{MerchantID: merchantID, PspID: p.psp, SourceKind: purchaseSource, SourceKey: p.decl.SourceID}); err == nil {
		return false, nil
	} else if !db.IsNotFound(err) {
		return false, err
	}
	lines := make([]unpricedLine, len(p.lines))
	for i, l := range p.lines {
		lines[i] = unpricedLine{ProductID: l.product.ID, Quantity: l.quantity, Description: l.description, AccessEndsAt: l.accessEnds}
		if l.price != nil {
			id := l.price.ID
			lines[i].PriceID = &id
		}
	}
	encoded, err := json.Marshal(lines)
	if err != nil {
		return false, err
	}
	var settlement []byte
	if s := p.decl.Settlement; s != nil {
		if settlement, err = json.Marshal(s); err != nil {
			return false, err
		}
	}
	row, err := q.InsertUnpricedPurchase(ctx, gen.InsertUnpricedPurchaseParams{MerchantID: merchantID, SourceID: p.decl.SourceID, CustomerID: p.decl.Customer.UUID(),
		PspID: p.psp, Rail: strings.ToLower(strings.TrimSpace(string(p.decl.Rail))), TransactionID: p.decl.TransactionID, Currency: p.currency,
		PaidAt: p.decl.PaidAt.UTC(), Lines: encoded, Settlement: settlement, Evidence: []byte(p.decl.Evidence)})
	if db.IsNotFound(err) {
		prior, err := q.GetUnpricedPurchase(ctx, gen.GetUnpricedPurchaseParams{MerchantID: merchantID, SourceID: p.decl.SourceID, PspID: p.psp, TransactionID: p.decl.TransactionID})
		if err != nil {
			return false, err
		}
		if prior.SourceID != p.decl.SourceID || prior.TransactionID != p.decl.TransactionID || prior.PspID != p.psp || prior.CustomerID != p.decl.Customer.UUID() {
			return false, observed.ErrConflict
		}
		return false, nil
	} else if err != nil {
		return false, err
	}
	ledger := grants.New(q, merchantID)
	ledger.SetClock(func() time.Time { return now.UTC() })
	for _, w := range purchaseWindows(p) {
		_, refused, err := ledger.ReconcileImportedProduct(ctx, p.decl.Customer.UUID(), w.product, unpricedGrantSource(row.ID, w.product), &w.start, w.end, false, now)
		if err != nil {
			return false, err
		}
		if refused != "" {
			return false, fmt.Errorf("grant the access of unpriced sale %s: %s", p.decl.SourceID, refused)
		}
	}
	evidence, _ := json.Marshal(map[string]any{"source_id": p.decl.SourceID, "psp_id": billing.PSPID(p.psp).String(), "rail": row.Rail,
		"transaction_id": p.decl.TransactionID, "currency": p.currency, "paid_at": p.decl.PaidAt.UTC().Format(time.RFC3339), "settlement": p.decl.Settlement})
	action := "Declared sale " + p.decl.SourceID + " has no recorded amount: its access is granted, and revenue and cash leave it out. A later import stating its amount records it."
	if _, err := q.UpsertReconciliationFinding(ctx, gen.UpsertReconciliationFindingParams{MerchantID: merchantID,
		FindingType: FindingPurchaseAmountUnknown, SubjectKey: "purchase:" + p.decl.SourceID, Severity: "medium", Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence}); err != nil {
		return false, err
	}
	return true, nil
}

// priceUnpricedPurchase links an unpriced sale to the payment that now
// records it, and ends its import grants: the purchase's own grant holds its
// access from paid_at.
func priceUnpricedPurchase(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, p plannedPurchase, row gen.BillingUnpricedPurchase, payment uuid.UUID, now time.Time) error {
	ledger := grants.New(q, merchantID)
	ledger.SetClock(func() time.Time { return now.UTC() })
	for _, w := range purchaseWindows(p) {
		// A book at the first one's horizon cannot end its grant; the
		// windows agree, so access is the same either way.
		if _, _, err := ledger.ReconcileImportedProduct(ctx, p.decl.Customer.UUID(), w.product, unpricedGrantSource(row.ID, w.product), &w.start, w.end, true, now); err != nil {
			return err
		}
	}
	if _, err := q.PriceUnpricedPurchase(ctx, gen.PriceUnpricedPurchaseParams{MerchantID: merchantID, ID: row.ID, PaymentID: payment, Now: now}); err != nil {
		return err
	}
	_, err := q.ResolveStandingFinding(ctx, gen.ResolveStandingFindingParams{MerchantID: merchantID, FindingType: FindingPurchaseAmountUnknown, SubjectKey: "purchase:" + p.decl.SourceID})
	return err
}

// unpricedGrantSource keys the import grant an unpriced sale gave a product.
func unpricedGrantSource(sale, product uuid.UUID) string {
	return "unpriced_purchase:" + sale.String() + ":" + product.String()
}

// purchaseWindow is the access a purchase's lines give one product: from
// paid_at to the latest of its lines' ends (a line without access_ends_at
// takes its price's access duration; one without a price grants none), nil
// when indefinite.
type purchaseWindow struct {
	product uuid.UUID
	start   time.Time
	end     *time.Time
}

// purchaseWindows are a purchase's access windows by product, in line
// order. A credit pack's lines grant no access.
func purchaseWindows(p plannedPurchase) []purchaseWindow {
	start := p.decl.PaidAt.UTC().Truncate(time.Microsecond)
	var out []purchaseWindow
	at := map[uuid.UUID]int{}
	indefinite := map[uuid.UUID]bool{}
	for _, l := range p.lines {
		if len(l.product.CreditGrant) > 0 && string(l.product.CreditGrant) != "null" {
			continue
		}
		if l.price == nil && l.accessEnds == nil {
			continue // no recorded window, and no price to take one from
		}
		end := lineWindow(l, start).End
		i, ok := at[l.product.ID]
		if !ok {
			i = len(out)
			at[l.product.ID] = i
			out = append(out, purchaseWindow{product: l.product.ID, start: start})
		}
		switch w := &out[i]; {
		case end == nil:
			indefinite[l.product.ID], w.end = true, nil
		case !indefinite[l.product.ID] && (w.end == nil || end.After(*w.end)):
			e := end.UTC().Truncate(time.Microsecond)
			w.end = &e
		}
	}
	return out
}

// lineWindow is the access one line sold from start: its access_ends_at,
// else its price's access duration (nil end: indefinite).
func lineWindow(l plannedLine, start time.Time) grants.PurchaseWindow {
	if l.accessEnds != nil {
		end := l.accessEnds.UTC()
		return grants.PurchaseWindow{Start: start, End: &end}
	}
	if l.price == nil {
		return grants.PurchaseWindow{Start: start}
	}
	return grants.AccessWindow(models.DerefIntPtr(l.price.AccessDurationHours), start)
}

// grantPurchaseAccess grants each product its lines bought (purchaseWindows).
// A credit pack's credits are not deposited: an imported sale does not know
// what was spent.
func grantPurchaseAccess(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, p plannedPurchase, paymentID uuid.UUID) error {
	ledger := grants.New(q, merchantID)
	for _, w := range purchaseWindows(p) {
		product := w.product
		g, created, err := ledger.GrantAccessOnce(ctx, grants.GrantInput{Customer: p.decl.Customer.UUID(), Product: &product, Kind: grants.Access,
			Source: grants.Purchase, SourceID: paymentID.String(), Payment: &paymentID, StartsAt: w.start, EndsAt: w.end})
		if err != nil {
			return err
		}
		if created {
			if err := ledger.MaterializeGrant(ctx, g); err != nil {
				return err
			}
		}
	}
	return nil
}

// attributeCharges keeps the book's approved charges whose id is not the
// provider's as findings: evidence, never a payment.
func attributeCharges(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, facts []reconcile.DeclaredSubscriptionFact, unverified []DeclaredTransaction) error {
	byRail := map[string]reconcile.DeclaredSubscriptionFact{}
	for _, f := range facts {
		byRail[f.RailSubscriptionID] = f
	}
	for _, t := range unverified {
		f := byRail[t.RailSubscriptionID]
		var id *uuid.UUID
		sub, err := q.GetSubscriptionByPSPSubID(ctx, gen.GetSubscriptionByPSPSubIDParams{MerchantID: merchantID, PspID: f.PspID, Rail: f.Rail, RailSubscriptionID: f.RailSubscriptionID})
		switch {
		case err == nil:
			id = &sub.ID
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if err := reconcile.RecordUnverifiedTransaction(ctx, q, merchantID, f.PspID, t.TransactionID, id, "the transaction id is not the provider's: NMI and CCBill ids are digits"); err != nil {
			return err
		}
	}
	return nil
}

// queueSaleRecovery queues one read of the rail for the book's Solana sales
// still without their amount, after they commit; a later book queues it
// again.
func queueSaleRecovery(ctx context.Context, database *db.DB, merchantID uuid.UUID, plans []plannedPurchase) error {
	var ids []uuid.UUID
	q := database.Gen(ctx)
	for _, p := range plans {
		if !p.unpriced || !strings.EqualFold(strings.TrimSpace(string(p.decl.Rail)), string(models.RailSolana)) {
			continue
		}
		row, err := q.GetUnpricedPurchase(ctx, gen.GetUnpricedPurchaseParams{MerchantID: merchantID, SourceID: p.decl.SourceID, PspID: p.psp, TransactionID: p.decl.TransactionID})
		if db.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}
		if row.PaymentID == nil {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	args := reconcile.ImportRecoveryArgs{MerchantID: merchantID, Purchases: ids}
	opts := args.InsertOpts()
	if err := database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := database.InsertRiverJobTx(ctx, tx, args, &opts)
		return err
	}); err != nil {
		return fmt.Errorf("queue the sales' recovery read: %w", err)
	}
	return nil
}
