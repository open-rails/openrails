package usagestreams

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/creditnotes"
	"github.com/open-rails/openrails/internal/modules/invoices/invoiceevent"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// BackfillDiffLineStored is the native-unit JSON representation persisted in
// billing.usage_backfill_diffs.lines.
type BackfillDiffLineStored struct {
	MeterKey                string     `json:"meter_key"`
	Cell                    string     `json:"cell,omitempty"`
	PriceID                 *uuid.UUID `json:"price_id,omitempty"`
	PublicPriceID           string     `json:"public_price_id,omitempty"`
	CustomerPriceOverrideID *uuid.UUID `json:"customer_price_override_id,omitempty"`
	BilledQuantity          int64      `json:"billed_quantity"`
	ExpectedQuantity        int64      `json:"expected_quantity"`
	BilledAmount            int64      `json:"billed_amount"`
	ExpectedAmount          int64      `json:"expected_amount"`
	DiffAmount              int64      `json:"diff_amount"`
}

// BackfillDiffCanonical is the canonical digest input for one closed-period
// expected-vs-billed diff row.
type BackfillDiffCanonical struct {
	CustomerID      uuid.UUID                `json:"customer_id"`
	Currency        string                   `json:"currency"`
	PeriodStartsAt  time.Time                `json:"period_starts_at"`
	PeriodEndsAt    time.Time                `json:"period_ends_at"`
	TargetInvoiceID uuid.UUID                `json:"target_invoice_id"`
	BilledAmount    int64                    `json:"billed_amount"`
	ExpectedAmount  int64                    `json:"expected_amount"`
	DiffAmount      int64                    `json:"diff_amount"`
	Resolution      string                   `json:"resolution"`
	Lines           []BackfillDiffLineStored `json:"lines"`
}

// ClassifyBackfillDiffResolution maps a signed expected - billed diff to its
// GAAP settlement artifact: credit_note (<0), adjustment_invoice (>0), or none (=0).
func ClassifyBackfillDiffResolution(diffAmount int64) billing.UsageBackfillDiffResolution {
	switch {
	case diffAmount < 0:
		return billing.UsageBackfillDiffCreditNote
	case diffAmount > 0:
		return billing.UsageBackfillDiffAdjustmentInvoice
	default:
		return billing.UsageBackfillDiffNone
	}
}

// ComputeBackfillDiffDigest returns the canonical 32-byte SHA-256 digest over
// a backfill's closed-period diffs, sorting both diffs and per-diff lines so
// insertion or map iteration order never affects the digest.
func ComputeBackfillDiffDigest(backfillID uuid.UUID, diffs []BackfillDiffCanonical) []byte {
	sorted := make([]BackfillDiffCanonical, len(diffs))
	for i, d := range diffs {
		lines := slices.Clone(d.Lines)
		sortDiffLines(lines)
		d.PeriodStartsAt = d.PeriodStartsAt.UTC()
		d.PeriodEndsAt = d.PeriodEndsAt.UTC()
		d.Lines = lines
		sorted[i] = d
	}
	slices.SortFunc(sorted, func(a, b BackfillDiffCanonical) int {
		return cmp.Or(
			compareUUID(a.CustomerID, b.CustomerID),
			strings.Compare(a.Currency, b.Currency),
			a.PeriodStartsAt.Compare(b.PeriodStartsAt),
			compareUUID(a.TargetInvoiceID, b.TargetInvoiceID),
		)
	})
	raw, _ := json.Marshal(struct {
		BackfillID uuid.UUID               `json:"backfill_id"`
		Diffs      []BackfillDiffCanonical `json:"diffs"`
	}{
		BackfillID: backfillID,
		Diffs:      sorted,
	})
	sum := sha256.Sum256(raw)
	return sum[:]
}

func sortDiffLines(lines []BackfillDiffLineStored) {
	slices.SortFunc(lines, func(a, b BackfillDiffLineStored) int {
		return cmp.Or(
			strings.Compare(a.MeterKey, b.MeterKey),
			strings.Compare(a.Cell, b.Cell),
			compareUUIDPtr(a.PriceID, b.PriceID),
			compareUUIDPtr(a.CustomerPriceOverrideID, b.CustomerPriceOverrideID),
		)
	})
}

func compareUUIDPtr(a, b *uuid.UUID) int {
	if a == nil && b == nil {
		return 0
	}
	if a == nil {
		return -1
	}
	if b == nil {
		return 1
	}
	return compareUUID(*a, *b)
}

type closedPeriodKey struct {
	customerID      uuid.UUID
	currency        string
	targetInvoiceID uuid.UUID
}

type closedPeriodBucket struct {
	invoice      gen.BillingInvoice
	stagedEvents []eventstore.UsageEvent
}

func validateClosedPeriodMode(mode billing.UsageBackfillClosedPeriodMode) (billing.UsageBackfillClosedPeriodMode, error) {
	if mode == "" {
		return billing.UsageBackfillClosedPeriodRefuse, nil
	}
	switch mode {
	case billing.UsageBackfillClosedPeriodRefuse, billing.UsageBackfillClosedPeriodPreview:
		return mode, nil
	default:
		return "", invalid("closed_period_mode", "closed_period_mode must be refuse or preview")
	}
}

func backfillDiffsToPublic(reg currency.Registry, rows []gen.BillingUsageBackfillDiff) ([]billing.UsageBackfillDiff, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]billing.UsageBackfillDiff, 0, len(rows))
	for _, r := range rows {
		var storedLines []BackfillDiffLineStored
		if len(r.Lines) > 0 {
			if err := json.Unmarshal(r.Lines, &storedLines); err != nil {
				return nil, fmt.Errorf("decode backfill diff %s lines: %w", r.ID, err)
			}
		}
		billedDec, err := moneyutil.FormatWire(reg, r.BilledAmount, r.Currency)
		if err != nil {
			return nil, err
		}
		expectedDec, err := moneyutil.FormatWire(reg, r.ExpectedAmount, r.Currency)
		if err != nil {
			return nil, err
		}
		diffDec, err := moneyutil.FormatWire(reg, r.DiffAmount, r.Currency)
		if err != nil {
			return nil, err
		}
		wireLines := make([]billing.UsageBackfillDiffLine, 0, len(storedLines))
		for _, sl := range storedLines {
			bAmt, err := moneyutil.FormatWire(reg, sl.BilledAmount, r.Currency)
			if err != nil {
				return nil, err
			}
			eAmt, err := moneyutil.FormatWire(reg, sl.ExpectedAmount, r.Currency)
			if err != nil {
				return nil, err
			}
			dAmt, err := moneyutil.FormatWire(reg, sl.DiffAmount, r.Currency)
			if err != nil {
				return nil, err
			}
			wl := billing.UsageBackfillDiffLine{
				MeterKey:         sl.MeterKey,
				Cell:             sl.Cell,
				BilledQuantity:   catalog.FormatQuantity(sl.BilledQuantity),
				ExpectedQuantity: catalog.FormatQuantity(sl.ExpectedQuantity),
				BilledAmount:     bAmt,
				ExpectedAmount:   eAmt,
				DiffAmount:       dAmt,
			}
			if sl.PublicPriceID != "" {
				if pid, perr := billing.ParsePriceID(sl.PublicPriceID); perr == nil && !pid.IsZero() {
					wl.PriceID = &pid
				}
			}
			if sl.CustomerPriceOverrideID != nil {
				oid := billing.CustomerPriceOverrideID(*sl.CustomerPriceOverrideID)
				wl.CustomerPriceOverrideID = &oid
			}
			wireLines = append(wireLines, wl)
		}
		d := billing.UsageBackfillDiff{
			ID:              billing.UsageBackfillDiffID(r.ID),
			CustomerID:      billing.CustomerID(r.CustomerID),
			Currency:        catalog.Currency(r.Currency),
			PeriodStartsAt:  r.PeriodStartsAt.UTC(),
			PeriodEndsAt:    r.PeriodEndsAt.UTC(),
			TargetInvoiceID: billing.InvoiceID(r.TargetInvoiceID),
			BilledAmount:    billedDec,
			ExpectedAmount:  expectedDec,
			DiffAmount:      diffDec,
			Lines:           wireLines,
			Resolution:      billing.UsageBackfillDiffResolution(r.Resolution),
			AppliedAt:       r.AppliedAt,
		}
		if r.CreditNoteID != nil {
			id := billing.CreditNoteID(*r.CreditNoteID)
			d.CreditNoteID = &id
		}
		if r.AdjustmentInvoiceID != nil {
			id := billing.InvoiceID(*r.AdjustmentInvoiceID)
			d.AdjustmentInvoiceID = &id
		}
		out = append(out, d)
	}
	return out, nil
}

func backfillWithDiffsToPublic(ctx context.Context, q *gen.Queries, reg currency.Registry, row gen.BillingUsageBackfillJob) (*billing.UsageBackfill, error) {
	out, err := backfillToPublic(row)
	if err != nil {
		return nil, err
	}
	diffRows, err := q.ListUsageBackfillDiffs(ctx, gen.ListUsageBackfillDiffsParams{
		MerchantID: row.MerchantID,
		BackfillID: row.ID,
	})
	if err != nil {
		return nil, err
	}
	diffs, err := backfillDiffsToPublic(reg, diffRows)
	if err != nil {
		return nil, err
	}
	out.Diffs = diffs
	return out, nil
}

func buildDiffLines(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	billedLines []gen.ListUsageInvoiceMeteredLinesRow,
	expectedLines []ledger.BackfillRatedLine,
) ([]BackfillDiffLineStored, int64, error) {
	type lineKey struct {
		meter      string
		cell       string
		priceID    uuid.UUID
		overrideID uuid.UUID
	}
	combined := map[lineKey]*BackfillDiffLineStored{}
	var billedTotal int64

	publicPrices := map[uuid.UUID]string{}
	lookupPublicPrice := func(id uuid.UUID) (string, error) {
		if pid, ok := publicPrices[id]; ok {
			return pid, nil
		}
		pr, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchantID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				publicPrices[id] = ""
				return "", nil
			}
			return "", err
		}
		publicPrices[id] = pr.PublicID
		return pr.PublicID, nil
	}

	for _, bl := range billedLines {
		billedTotal += bl.Amount
		meter := ""
		if bl.Source != nil {
			meter = strings.TrimPrefix(*bl.Source, "metered:")
		}
		cell := ""
		if bl.Cell != nil {
			cell = *bl.Cell
		}
		var pid, oid uuid.UUID
		if bl.PriceID != nil {
			pid = *bl.PriceID
		}
		if bl.CustomerPriceOverrideID != nil {
			oid = *bl.CustomerPriceOverrideID
		}
		k := lineKey{meter: meter, cell: cell, priceID: pid, overrideID: oid}
		entry := combined[k]
		if entry == nil {
			entry = &BackfillDiffLineStored{MeterKey: meter, Cell: cell}
			if pid != uuid.Nil {
				id := pid
				entry.PriceID = &id
				pub, err := lookupPublicPrice(pid)
				if err != nil {
					return nil, 0, err
				}
				entry.PublicPriceID = pub
			}
			if oid != uuid.Nil {
				id := oid
				entry.CustomerPriceOverrideID = &id
			}
			combined[k] = entry
		}
		if bl.MeteredQuantity != nil {
			entry.BilledQuantity += *bl.MeteredQuantity
		}
		entry.BilledAmount += bl.Amount
	}

	for _, el := range expectedLines {
		var pid, oid uuid.UUID
		if el.PriceID != nil {
			pid = *el.PriceID
		}
		if el.CustomerPriceOverrideID != nil {
			oid = *el.CustomerPriceOverrideID
		}
		k := lineKey{meter: el.MeterKey, cell: el.Cell, priceID: pid, overrideID: oid}
		entry := combined[k]
		if entry == nil {
			entry = &BackfillDiffLineStored{MeterKey: el.MeterKey, Cell: el.Cell}
			if pid != uuid.Nil {
				id := pid
				entry.PriceID = &id
				if el.PublicPriceID != nil {
					entry.PublicPriceID = el.PublicPriceID.String()
				} else {
					pub, err := lookupPublicPrice(pid)
					if err != nil {
						return nil, 0, err
					}
					entry.PublicPriceID = pub
				}
			}
			if oid != uuid.Nil {
				id := oid
				entry.CustomerPriceOverrideID = &id
			}
			combined[k] = entry
		}
		entry.ExpectedQuantity += el.Quantity
		entry.ExpectedAmount += el.Amount
	}

	out := make([]BackfillDiffLineStored, 0, len(combined))
	for _, entry := range combined {
		entry.DiffAmount = entry.ExpectedAmount - entry.BilledAmount
		out = append(out, *entry)
	}
	sortDiffLines(out)
	return out, billedTotal, nil
}

// ApplyBackfill verifies the preview digest, applies closed diffs, and admits
// staged open events through normal backfill intake.
func (s Syncer) ApplyBackfill(
	ctx context.Context,
	idempotencyKey string,
	id billing.UsageBackfillID,
	p billing.ApplyUsageBackfillParams,
) (*billing.UsageBackfill, bool, error) {
	if id.IsZero() {
		return nil, false, errUsageBackfillNotFound()
	}
	if _, err := optionalIdempotencyKey(idempotencyKey); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(idempotencyKey) == "" {
		return nil, false, apperr.New(http.StatusBadRequest, billing.CodeIdempotencyKeyRequired, "Idempotency-Key header is required")
	}
	expectedHex := strings.ToLower(strings.TrimSpace(p.ExpectedDiffDigest))
	expectedBytes, err := hex.DecodeString(expectedHex)
	if err != nil || len(expectedBytes) != 32 {
		return nil, false, invalid("expected_diff_digest", "expected_diff_digest must be a 64-character hex SHA-256 digest")
	}
	store := s.DB.EventStore()
	if store == nil {
		return nil, false, eventstore.Required("usage")
	}
	if err := store.Availability(); err != nil {
		return nil, false, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, false, err
	}
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, false, err
	}

	// Pre-read diffs to identify any merchant-unit credit note allocations so
	// UnitsLock is acquired before customer locks.
	preDiffs, err := s.DB.Gen(ctx).ListUsageBackfillDiffs(ctx, gen.ListUsageBackfillDiffsParams{
		MerchantID: mid.UUID(),
		BackfillID: id.UUID(),
	})
	if err != nil {
		return nil, false, err
	}
	var unitCurrencies []string
	for _, d := range preDiffs {
		if d.DiffAmount < 0 && currency.IsUnitCode(d.Currency) && !slices.Contains(unitCurrencies, d.Currency) {
			unitCurrencies = append(unitCurrencies, d.Currency)
		}
	}

	var (
		out      *billing.UsageBackfill
		replayed bool
	)
	now := s.Now().UTC().Truncate(time.Microsecond)
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txDB := s.DB.NewWithPgxTx(tx)
		q := txDB.Gen(ctx)
		book := ledger.NewBook(q, mid.UUID(), func() time.Time { return now })
		for _, cur := range unitCurrencies {
			if _, err := book.UnitScale(ctx, cur); err != nil {
				return err
			}
		}

		if _, err := q.ReadMerchantSettingsLock(ctx, mid.UUID()); err != nil {
			return err
		}

		row, err := q.GetUsageBackfillJobForUpdate(ctx, gen.GetUsageBackfillJobForUpdateParams{
			MerchantID: mid.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errUsageBackfillNotFound()
		}
		if err != nil {
			return err
		}

		if row.Status == string(billing.UsageBackfillCompleted) && row.ConfirmedAt != nil {
			if len(row.DiffDigest) != 32 || subtle.ConstantTimeCompare(row.DiffDigest, expectedBytes) != 1 {
				return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "backfill diff digest mismatch").WithParam("expected_diff_digest")
			}
			replayed = true
			out, err = backfillWithDiffsToPublic(ctx, q, reg, row)
			return err
		}
		if row.Status != string(billing.UsageBackfillPendingConfirmation) {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict,
				fmt.Sprintf("usage backfill is %s and cannot be applied", row.Status))
		}
		if len(row.DiffDigest) != 32 || subtle.ConstantTimeCompare(row.DiffDigest, expectedBytes) != 1 {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict, "backfill diff digest mismatch").WithParam("expected_diff_digest")
		}

		var openEvents []billing.UsageEvent
		if err := json.Unmarshal(row.StagedOpenEvents, &openEvents); err != nil {
			return err
		}

		// Lock all distinct affected customers in sorted UUID order before
		// locking their diffs, as erasure also takes the customer lock first.
		var custIDs []uuid.UUID
		seenCust := map[uuid.UUID]bool{}
		for _, d := range preDiffs {
			if !seenCust[d.CustomerID] {
				seenCust[d.CustomerID] = true
				custIDs = append(custIDs, d.CustomerID)
			}
		}
		for _, ev := range openEvents {
			cid := ev.CustomerID.UUID()
			if !seenCust[cid] {
				seenCust[cid] = true
				custIDs = append(custIDs, cid)
			}
		}
		slices.SortFunc(custIDs, compareUUID)
		for _, cid := range custIDs {
			if s.Allows != nil && !s.Allows(billing.CustomerID(cid)) {
				return apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
					"the credential's customer scope does not include the customer").WithParam("customer_id")
			}
		}
		if len(openEvents) > 0 {
			if err := db.EnsureCustomerRowsQ(ctx, q, mid.UUID(), custIDs); err != nil {
				return err
			}
		}
		for _, cid := range custIDs {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: cid}); err != nil {
				return err
			}
		}

		diffs, err := q.ListUsageBackfillDiffsForUpdate(ctx, gen.ListUsageBackfillDiffsForUpdateParams{
			MerchantID: mid.UUID(),
			BackfillID: row.ID,
		})
		if err != nil {
			return err
		}

		profiles, err := ledger.InvoiceProfilesTx(ctx, q, mid.UUID(), custIDs)
		if err != nil {
			return err
		}

		allStaged := []eventstore.UsageEvent{}
		for _, d := range diffs {
			if d.AppliedAt != nil || d.Resolution == string(billing.UsageBackfillDiffInsufficientDetail) {
				continue
			}
			targetInv, err := q.LockInvoice(ctx, gen.LockInvoiceParams{
				MerchantID: mid.UUID(),
				ID:         d.TargetInvoiceID,
			})
			if err != nil {
				return fmt.Errorf("lock target usage invoice %s: %w", d.TargetInvoiceID, err)
			}
			if targetInv.Origin != string(billing.InvoiceOriginUsage) ||
				(targetInv.Status != string(billing.InvoiceOpen) && targetInv.Status != string(billing.InvoicePaid)) ||
				targetInv.FinalizedAt == nil || targetInv.Number == nil {
				return apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					fmt.Sprintf("target usage invoice %s is %s and cannot accept closed-period backfill adjustments",
						billing.InvoiceID(targetInv.ID), targetInv.Status))
			}

			billedLines, err := q.ListUsageInvoiceMeteredLines(ctx, gen.ListUsageInvoiceMeteredLinesParams{
				MerchantID: mid.UUID(),
				InvoiceID:  targetInv.ID,
			})
			if err != nil {
				return err
			}
			billedAmount, err := q.SumAppliedBackfillDiffsForInvoice(ctx, gen.SumAppliedBackfillDiffsForInvoiceParams{
				MerchantID:      mid.UUID(),
				TargetInvoiceID: targetInv.ID,
			})
			if err != nil {
				return err
			}
			for _, line := range billedLines {
				billedAmount += line.Amount
			}
			if billedAmount != d.BilledAmount {
				return apperr.New(http.StatusConflict, billing.CodeResourceConflict,
					fmt.Sprintf("billed usage for invoice %s changed since the backfill preview; preview again", billing.InvoiceID(targetInv.ID)))
			}

			var staged []eventstore.UsageEvent
			if len(d.StagedEvents) > 0 {
				if err := json.Unmarshal(d.StagedEvents, &staged); err != nil {
					return fmt.Errorf("decode staged events for backfill diff %s: %w", d.ID, err)
				}
			}

			var creditNoteID, adjInvoiceID *uuid.UUID
			switch {
			case d.DiffAmount < 0:
				cnID, err := s.applyBackfillCreditNoteTx(ctx, txDB, q, book, row, d, targetInv, now)
				if err != nil {
					return err
				}
				creditNoteID = &cnID
			case d.DiffAmount > 0:
				invID, err := s.applyBackfillAdjustmentInvoiceTx(ctx, q, row, d, targetInv, profiles[d.CustomerID], now)
				if err != nil {
					return err
				}
				adjInvoiceID = &invID
			}

			if len(staged) > 0 {
				if err := s.recordStagedUsagePositionsTx(ctx, q, mid.UUID(), d, staged, now); err != nil {
					return err
				}
				allStaged = append(allStaged, staged...)
			}

			if _, err := q.MarkUsageBackfillDiffApplied(ctx, gen.MarkUsageBackfillDiffAppliedParams{
				MerchantID:          mid.UUID(),
				ID:                  d.ID,
				CreditNoteID:        creditNoteID,
				AdjustmentInvoiceID: adjInvoiceID,
				Now:                 now,
			}); err != nil {
				return err
			}
		}

		if len(openEvents) > 0 {
			b := &batch{events: openEvents, reg: reg}
			if _, err := s.backfillBatchTx(ctx, q, tx, mid.UUID(), b, allStaged); err != nil {
				return err
			}
		} else if len(allStaged) > 0 {
			if err := store.InsertUsage(ctx, allStaged); err != nil {
				return err
			}
		}

		confirmedRow, err := q.ConfirmUsageBackfillJob(ctx, gen.ConfirmUsageBackfillJobParams{
			MerchantID: mid.UUID(),
			ID:         row.ID,
			Now:        now,
		})
		if err != nil {
			return err
		}
		out, err = backfillWithDiffsToPublic(ctx, q, reg, confirmedRow)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return out, replayed, nil
}

func (s Syncer) applyBackfillCreditNoteTx(
	ctx context.Context,
	txDB *db.DB,
	q *gen.Queries,
	book *ledger.Book,
	job gen.BillingUsageBackfillJob,
	diff gen.BillingUsageBackfillDiff,
	targetInv gen.BillingInvoice,
	now time.Time,
) (uuid.UUID, error) {
	cnKey := "bfcn:" + diff.ID.String()
	if existing, err := q.GetCreditNoteByIdempotencyKey(ctx, gen.GetCreditNoteByIdempotencyKeyParams{
		MerchantID:     job.MerchantID,
		IdempotencyKey: cnKey,
	}); err == nil {
		return existing.ID, nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, err
	}

	creditTotal := -diff.DiffAmount
	var appliedToInv int64
	if targetInv.Status == string(billing.InvoiceOpen) {
		appliedToInv = min(creditTotal, usage.Due(targetInv))
	}
	walletCredit := creditTotal - appliedToInv

	seq, err := q.NextDocumentSequenceNumber(ctx, gen.NextDocumentSequenceNumberParams{
		MerchantID: job.MerchantID,
		DocKind:    creditnotes.DocKindCreditNote,
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("allocate credit note sequence: %w", err)
	}
	number := creditnotes.FormatNumber(seq)
	cnID := uuidutil.NewV7()

	var walletGrantID *uuid.UUID
	if walletCredit > 0 {
		desc := "Credit note " + number
		grant, err := book.Issue(ctx, ledger.Issue{
			Customer:    diff.CustomerID,
			Currency:    diff.Currency,
			Amount:      walletCredit,
			Funding:     ledger.Grant,
			Source:      creditnotes.WalletGrantSource,
			SourceID:    creditnotes.WalletGrantSourceID(cnID),
			Invoker:     "openrails",
			Description: &desc,
			EffectiveAt: now,
		})
		if err != nil {
			return uuid.Nil, fmt.Errorf("issue backfill credit note wallet grant: %w", err)
		}
		gid := grant.ID
		walletGrantID = &gid
	}

	if appliedToInv > 0 {
		if _, err := usage.ApplyCreditNote(ctx, txDB, targetInv, appliedToInv, now); err != nil {
			return uuid.Nil, fmt.Errorf("apply backfill credit note to usage invoice: %w", err)
		}
	}

	memo := fmt.Sprintf("Closed-period usage backfill %s: %s", billing.UsageBackfillID(job.ID), job.Reason)
	if len(memo) > creditnotes.MaxMemoBytes {
		memo = memo[:creditnotes.MaxMemoBytes]
	}
	digestSum := sha256.Sum256([]byte(cnKey))
	cnRow, err := q.CreateCreditNote(ctx, gen.CreateCreditNoteParams{
		MerchantID:             job.MerchantID,
		ID:                     cnID,
		InvoiceID:              targetInv.ID,
		InvoiceNumber:          *targetInv.Number,
		CustomerID:             diff.CustomerID,
		SequenceNumber:         seq,
		Number:                 number,
		Currency:               diff.Currency,
		Subtotal:               creditTotal,
		TaxAmount:              0,
		TaxInclusiveAmount:     0,
		Total:                  creditTotal,
		RefundAmount:           0,
		CreditAmount:           walletCredit,
		AppliedToInvoiceAmount: appliedToInv,
		OutOfBandAmount:        0,
		CreditGrantID:          walletGrantID,
		Reason:                 string(billing.CreditNoteReasonBillingError),
		Memo:                   &memo,
		IdempotencyKey:         cnKey,
		RequestDigest:          digestSum[:],
		IssuedAt:               now,
		Now:                    now,
	})
	if err != nil {
		return uuid.Nil, err
	}

	lineDesc := fmt.Sprintf("Closed-period usage adjustment (%s to %s)",
		diff.PeriodStartsAt.UTC().Format(time.DateOnly), diff.PeriodEndsAt.UTC().Format(time.DateOnly))
	qtyOne := int32(1)
	if _, err := q.CreateCreditNoteLine(ctx, gen.CreateCreditNoteLineParams{
		MerchantID:         job.MerchantID,
		ID:                 uuidutil.NewV7(),
		CreditNoteID:       cnRow.ID,
		Position:           0,
		Type:               string(billing.CreditNoteLineCustomLineItem),
		Description:        lineDesc,
		Quantity:           &qtyOne,
		UnitAmount:         creditTotal,
		Amount:             creditTotal,
		TaxAmount:          0,
		TaxInclusiveAmount: 0,
		Now:                now,
	}); err != nil {
		return uuid.Nil, err
	}

	payload := hostevents.CreditNote{
		CreditNoteID:           billing.CreditNoteID(cnRow.ID),
		Number:                 cnRow.Number,
		InvoiceID:              billing.InvoiceID(cnRow.InvoiceID),
		InvoiceNumber:          cnRow.InvoiceNumber,
		CustomerID:             billing.CustomerID(cnRow.CustomerID),
		Currency:               catalog.Currency(cnRow.Currency),
		Subtotal:               cnRow.Subtotal,
		TaxAmount:              cnRow.TaxAmount,
		Total:                  cnRow.Total,
		RefundAmount:           cnRow.RefundAmount,
		CreditAmount:           cnRow.CreditAmount,
		AppliedToInvoiceAmount: cnRow.AppliedToInvoiceAmount,
		OutOfBandAmount:        cnRow.OutOfBandAmount,
		Reason:                 billing.CreditNoteReason(cnRow.Reason),
		IssuedAt:               cnRow.IssuedAt.UTC(),
	}
	if cnRow.CreditGrantID != nil {
		gid := billing.CreditGrantID(*cnRow.CreditGrantID)
		payload.CreditGrantID = &gid
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return uuid.Nil, err
	}
	amt := cnRow.Total
	cur := cnRow.Currency
	if err := hostevents.Record(ctx, q, hostevents.Fact{
		MerchantID:  job.MerchantID,
		EventType:   string(billing.HostEventCreditNoteCreated),
		SubjectType: "credit_note",
		SubjectID:   cnRow.ID,
		Amount:      &amt,
		Currency:    &cur,
		OccurredAt:  now,
		Data:        rawPayload,
		DedupeKey:   "credit_note.created:" + cnRow.ID.String(),
	}); err != nil {
		return uuid.Nil, err
	}
	return cnRow.ID, nil
}

func (s Syncer) applyBackfillAdjustmentInvoiceTx(
	ctx context.Context,
	q *gen.Queries,
	job gen.BillingUsageBackfillJob,
	diff gen.BillingUsageBackfillDiff,
	targetInv gen.BillingInvoice,
	profile *ledger.CustomerInvoiceProfile,
	now time.Time,
) (uuid.UUID, error) {
	number, err := q.NextInvoiceNumber(ctx, job.MerchantID)
	if err != nil {
		return uuid.Nil, err
	}
	invoiceID := uuidutil.NewV7()
	dueAt := now
	collectionMethod := string(billing.CollectSendInvoice)
	if profile != nil {
		if profile.NetTermsDays > 0 {
			dueAt = now.Add(time.Duration(profile.NetTermsDays) * 24 * time.Hour)
		}
		if profile.CollectionMethod == string(billing.CollectChargeAutomatically) ||
			profile.CollectionMethod == string(billing.CollectSendInvoice) {
			collectionMethod = profile.CollectionMethod
		}
	}
	metaRaw, err := json.Marshal(map[string]string{
		"backfill_id":       billing.UsageBackfillID(job.ID).String(),
		"backfill_diff_id":  billing.UsageBackfillDiffID(diff.ID).String(),
		"target_invoice_id": billing.InvoiceID(targetInv.ID).String(),
		"idempotency_key":   "bfadj:" + diff.ID.String(),
	})
	if err != nil {
		return uuid.Nil, err
	}
	memo := fmt.Sprintf("Closed-period usage backfill adjustment %s: %s", billing.UsageBackfillID(job.ID), job.Reason)
	if err := q.CreateInvoice(ctx, gen.CreateInvoiceParams{
		MerchantID:         job.MerchantID,
		ID:                 invoiceID,
		CustomerID:         diff.CustomerID,
		Origin:             string(billing.InvoiceOriginMerchant),
		Currency:           diff.Currency,
		Subtotal:           diff.DiffAmount,
		TaxAmount:          0,
		TaxInclusiveAmount: 0,
		TaxProvider:        string(billing.TaxProviderNone),
		TaxExempt:          string(billing.TaxExemptNone),
		Total:              diff.DiffAmount,
		Number:             number,
		Memo:               &memo,
		DueAt:              &dueAt,
		Metadata:           metaRaw,
		Now:                now,
		CollectionMethod:   collectionMethod,
	}); err != nil {
		return uuid.Nil, err
	}

	lineDesc := fmt.Sprintf("Closed-period usage adjustment (%s to %s)",
		diff.PeriodStartsAt.UTC().Format(time.DateOnly), diff.PeriodEndsAt.UTC().Format(time.DateOnly))
	if err := q.CreateBackfillAdjustmentInvoiceLine(ctx, gen.CreateBackfillAdjustmentInvoiceLineParams{
		MerchantID:      job.MerchantID,
		ID:              uuidutil.NewV7(),
		InvoiceID:       invoiceID,
		CustomerID:      diff.CustomerID,
		Position:        0,
		Description:     lineDesc,
		Amount:          diff.DiffAmount,
		ServiceStartsAt: diff.PeriodStartsAt.UTC(),
		ServiceEndsAt:   diff.PeriodEndsAt.UTC(),
		Now:             now,
	}); err != nil {
		return uuid.Nil, err
	}

	createdInv := gen.BillingInvoice{
		MerchantID:    job.MerchantID,
		ID:            invoiceID,
		CustomerID:    diff.CustomerID,
		Status:        string(billing.InvoiceOpen),
		PaymentStatus: string(billing.PaymentIntentRequiresPaymentMethod),
		Total:         diff.DiffAmount,
		Currency:      diff.Currency,
		Number:        &number,
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceCreated), now, hostevents.Invoice{Number: &number}); err != nil {
		return uuid.Nil, err
	}
	if err := invoiceevent.Enqueue(ctx, q, &createdInv, string(billing.HostEventInvoiceFinalized), now, hostevents.Invoice{Number: &number}); err != nil {
		return uuid.Nil, err
	}
	return invoiceID, nil
}

func (s Syncer) recordStagedUsagePositionsTx(
	ctx context.Context,
	q *gen.Queries,
	merchantID uuid.UUID,
	diff gen.BillingUsageBackfillDiff,
	staged []eventstore.UsageEvent,
	now time.Time,
) error {
	type posKey struct {
		period  time.Time
		meter   string
		cell    string
		version uuid.UUID
	}
	type posVal struct {
		end      time.Time
		quantity int64
		stated   int64
	}
	acc := map[posKey]*posVal{}
	var versionIDs []uuid.UUID
	for _, ev := range staged {
		pStart := ev.PeriodStartsAt.UTC()
		pEnd := ev.PeriodEndsAt.UTC()
		if pEnd.IsZero() || !pEnd.After(pStart) {
			pEnd = diff.PeriodEndsAt.UTC()
		}
		for _, ch := range ev.Charges {
			k := posKey{period: pStart, meter: ch.Meter, cell: ch.Cell, version: ch.PriceID}
			v := acc[k]
			if v == nil {
				v = &posVal{end: pEnd}
				acc[k] = v
				versionIDs = append(versionIDs, ch.PriceID)
			}
			v.quantity += ch.Quantity
			v.stated += ch.Stated
		}
	}
	if len(acc) == 0 {
		return nil
	}
	slices.SortFunc(versionIDs, compareUUID)
	versionIDs = slices.Compact(versionIDs)
	priceRows, err := q.ListUsagePriceVersions(ctx, gen.ListUsagePriceVersionsParams{
		MerchantID: merchantID,
		Ids:        versionIDs,
	})
	if err != nil {
		return err
	}
	termsByVersion := map[uuid.UUID]uuid.UUID{}
	for _, r := range priceRows {
		termsByVersion[r.VersionID] = r.PriceID
	}

	arg := gen.AddUsagePositionsParams{
		MerchantID: merchantID,
		CustomerID: diff.CustomerID,
		Currency:   diff.Currency,
		Now:        now,
	}
	for k, v := range acc {
		termsID := k.version
		activationID := uuid.Nil
		if tid, ok := termsByVersion[k.version]; ok {
			termsID = tid
			if tid != k.version {
				activationID = k.version
			}
		}
		arg.PeriodStartsAts = append(arg.PeriodStartsAts, k.period)
		arg.PeriodEndsAts = append(arg.PeriodEndsAts, v.end)
		arg.MeterKeys = append(arg.MeterKeys, k.meter)
		arg.Cells = append(arg.Cells, k.cell)
		arg.PriceIds = append(arg.PriceIds, termsID)
		arg.ActivationIds = append(arg.ActivationIds, activationID)
		arg.Quantities = append(arg.Quantities, v.quantity)
		arg.Stateds = append(arg.Stateds, v.stated)
	}
	return q.AddUsagePositions(ctx, arg)
}

// DiscardBackfill marks a backfill preview discarded without posting usage.
// Replays idempotently if already discarded.
func (s Syncer) DiscardBackfill(
	ctx context.Context,
	id billing.UsageBackfillID,
	p billing.DiscardUsageBackfillParams,
) (*billing.UsageBackfill, error) {
	if id.IsZero() {
		return nil, errUsageBackfillNotFound()
	}
	if p.Reason != "" {
		if err := validateReason(p.Reason); err != nil {
			return nil, err
		}
	}
	if field := cardguard.PANField(p); field != "" {
		return nil, invalid(field, "a card number is accepted only in a card field")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	reg, err := merchantconfig.NewStore(s.DB).Registry(ctx)
	if err != nil {
		return nil, err
	}
	now := s.Now().UTC().Truncate(time.Microsecond)
	var out *billing.UsageBackfill
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		row, err := q.GetUsageBackfillJobForUpdate(ctx, gen.GetUsageBackfillJobForUpdateParams{
			MerchantID: mid.UUID(),
			ID:         id.UUID(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return errUsageBackfillNotFound()
		}
		if err != nil {
			return err
		}
		if row.Status == string(billing.UsageBackfillDiscarded) {
			out, err = backfillWithDiffsToPublic(ctx, q, reg, row)
			return err
		}
		if row.Status != string(billing.UsageBackfillPendingConfirmation) {
			return apperr.New(http.StatusConflict, billing.CodeResourceConflict,
				fmt.Sprintf("usage backfill is %s and cannot be discarded", row.Status))
		}
		updated, err := q.DiscardUsageBackfillJob(ctx, gen.DiscardUsageBackfillJobParams{
			MerchantID: mid.UUID(),
			ID:         row.ID,
			Now:        now,
		})
		if err != nil {
			return err
		}
		out, err = backfillWithDiffsToPublic(ctx, q, reg, updated)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s Syncer) createBackfillPreviewSync(
	ctx context.Context,
	merchantID uuid.UUID,
	reg currency.Registry,
	reason string,
	keyPtr *string,
	digest []byte,
	b *batch,
	windowFrom, windowTo *time.Time,
	customerFilter []billing.CustomerID,
	now time.Time,
) (*billing.UsageBackfill, bool, error) {
	store := s.DB.EventStore()
	if store == nil {
		return nil, false, eventstore.Required("usage")
	}
	var (
		out      *billing.UsageBackfill
		replayed bool
	)
	jobID := uuidutil.NewV7()
	err := s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.SetConfig(ctx, gen.SetConfigParams{Setting: "transaction_timeout", Value: strconv.Itoa(int(allowances.SyncTimeout / time.Millisecond)), IsLocal: true}); err != nil {
			return err
		}
		if err := setLockTimeout(ctx, q, lockBudget); err != nil {
			return err
		}
		if _, err := q.ReadMerchantSettingsLock(ctx, merchantID); err != nil {
			return err
		}

		// Discover any closed invoices in the optional re-rating window so we
		// can lock every affected customer up front in sorted UUID order.
		var windowInvoices []gen.BillingInvoice
		if windowFrom != nil && windowTo != nil {
			var filterUUIDs []uuid.UUID
			if len(customerFilter) > 0 {
				filterUUIDs = make([]uuid.UUID, len(customerFilter))
				for i, c := range customerFilter {
					filterUUIDs[i] = c.UUID()
				}
			}
			var err error
			windowInvoices, err = q.ListClosedUsageInvoicesInWindow(ctx, gen.ListClosedUsageInvoicesInWindowParams{
				MerchantID:  merchantID,
				WindowFrom:  windowFrom.UTC(),
				WindowTo:    windowTo.UTC(),
				CustomerIds: filterUUIDs,
			})
			if err != nil {
				return err
			}
		}

		var custIDs []uuid.UUID
		seenCust := map[uuid.UUID]bool{}
		addCust := func(id uuid.UUID) {
			if id != uuid.Nil && !seenCust[id] {
				seenCust[id] = true
				custIDs = append(custIDs, id)
			}
		}
		for i, ev := range b.events {
			if b.early[i] == nil && !ev.CustomerID.IsZero() {
				addCust(ev.CustomerID.UUID())
			}
		}
		for _, c := range customerFilter {
			addCust(c.UUID())
		}
		for _, inv := range windowInvoices {
			if s.Allows != nil && !s.Allows(billing.CustomerID(inv.CustomerID)) {
				return apperr.New(http.StatusForbidden, billing.CodeServiceCredentialCustomerScopeDenied,
					"the credential's customer scope does not include the customer").WithParam("customer_ids")
			}
			addCust(inv.CustomerID)
		}
		slices.SortFunc(custIDs, compareUUID)
		for _, cid := range custIDs {
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: cid}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		if keyPtr != nil {
			if existing, found, err := backfillByIdempotencyKey(ctx, q, reg, merchantID, *keyPtr, digest); err != nil {
				return err
			} else if found {
				out, replayed = existing, true
				return nil
			}
		}

		total := len(b.events)
		if _, err := q.InsertUsageBackfillJob(ctx, gen.InsertUsageBackfillJobParams{
			MerchantID:       merchantID,
			ID:               jobID,
			Reason:           reason,
			Status:           string(billing.UsageBackfillRunning),
			ClosedPeriodMode: string(billing.UsageBackfillClosedPeriodPreview),
			TotalEvents:      int32(total), // #nosec G115 -- bounded by UsageBackfillSyncLimit
			AcceptedCount:    0,
			RefusedCount:     0,
			RefusedDetails:   []byte("[]"),
			IdempotencyKey:   keyPtr,
			RequestDigest:    digest,
			CreatedAt:        now,
			StartedAt:        &now,
		}); err != nil {
			return err
		}

		closedBuckets := map[closedPeriodKey]*closedPeriodBucket{}
		for _, inv := range windowInvoices {
			k := closedPeriodKey{customerID: inv.CustomerID, currency: inv.Currency, targetInvoiceID: inv.ID}
			if _, ok := closedBuckets[k]; !ok {
				closedBuckets[k] = &closedPeriodBucket{invoice: inv}
			}
		}

		var refused []billing.UsageEventRefusal
		openEvents := []billing.UsageEvent{}
		if len(b.events) > 0 {
			// Roll back account preparation as well as withholding the usage itself.
			previewTx, err := tx.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = previewTx.Rollback(context.WithoutCancel(ctx)) }()
			refused, err = s.backfillPreviewBatchTx(ctx, gen.New(previewTx), previewTx, merchantID, b, closedBuckets, &openEvents)
			if err == nil {
				err = previewTx.Rollback(ctx)
			}
			if err != nil {
				return err
			}
		}
		if refused == nil {
			refused = []billing.UsageEventRefusal{}
		}
		// Refusals have no customer attribution. Persist only their classification.
		for _, refusal := range refused {
			*refusal.Error = billing.ErrorDetails{
				Type: refusal.Error.Type, Code: refusal.Error.Code, Message: string(refusal.Error.Code),
			}
		}
		refusedJSON, err := json.Marshal(refused)
		if err != nil {
			return err
		}
		refusedCount := len(refused)
		acceptedCount := max(total-refusedCount, 0)

		if len(closedBuckets) == 0 && len(openEvents) == 0 {
			finishedAt := s.Now().UTC()
			row, err := q.CompleteUsageBackfillJob(ctx, gen.CompleteUsageBackfillJobParams{
				MerchantID:     merchantID,
				ID:             jobID,
				AcceptedCount:  int32(acceptedCount), // #nosec G115 -- bounded by UsageBackfillSyncLimit
				RefusedCount:   int32(refusedCount),  // #nosec G115 -- bounded by UsageBackfillSyncLimit
				RefusedDetails: refusedJSON,
				Now:            finishedAt,
			})
			if err != nil {
				return err
			}
			out, err = backfillToPublic(row)
			return err
		}

		// Sort closed period buckets deterministically.
		keys := make([]closedPeriodKey, 0, len(closedBuckets))
		for k := range closedBuckets {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b closedPeriodKey) int {
			ia, ib := closedBuckets[a].invoice, closedBuckets[b].invoice
			return cmp.Or(
				compareUUID(a.customerID, b.customerID),
				strings.Compare(a.currency, b.currency),
				ia.PeriodStartsAt.Compare(*ib.PeriodStartsAt),
				compareUUID(a.targetInvoiceID, b.targetInvoiceID),
			)
		})

		canonicalDiffs := make([]BackfillDiffCanonical, 0, len(keys))
		mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
		ledgerSvc := s.Ledger.WithDatabase(s.DB.InTx(q))
		for _, k := range keys {
			bucket := closedBuckets[k]
			inv := bucket.invoice
			pStart := inv.PeriodStartsAt.UTC()
			pEnd := inv.PeriodEndsAt.UTC()
			custID := billing.CustomerID(inv.CustomerID)

			billedLines, err := q.ListUsageInvoiceMeteredLines(ctx, gen.ListUsageInvoiceMeteredLinesParams{
				MerchantID: merchantID,
				InvoiceID:  inv.ID,
			})
			if err != nil {
				return err
			}
			rawEvents, err := store.ListPeriodUsageEvents(mctx, custID, inv.Currency, pStart)
			if err != nil {
				return err
			}

			var rolledUp []eventstore.PeriodUsage
			insufficientDetail := false
			if len(rawEvents) == 0 {
				// A statement cut can separate the statement start from the
				// pricing periods on its lines. Check those periods before
				// treating the statement as entirely rolled up.
				seen := map[time.Time]bool{pStart: true}
				for _, line := range billedLines {
					if line.MeteredQuantity == nil {
						continue
					}
					period := line.PeriodStartsAt.UTC()
					if seen[period] {
						continue
					}
					seen[period] = true
					detail, err := store.ListPeriodUsageEvents(mctx, custID, inv.Currency, period)
					if err != nil {
						return err
					}
					if slices.ContainsFunc(detail, func(ev eventstore.UsageEvent) bool {
						return !ev.OccurredAt.Before(pStart) && ev.OccurredAt.Before(pEnd)
					}) {
						insufficientDetail = true
						break
					}
				}
				if !insufficientDetail {
					rolledUp, err = store.UsagePeriods(mctx, []billing.CustomerID{custID}, inv.Currency, pStart)
					if err != nil {
						return err
					}
				}
			} else {
				coverageEnd := pEnd
				if bucket := pEnd.Truncate(eventstore.HistoryBucket); bucket.Before(pEnd) && bucket.Before(now.Add(-store.EventsKept())) {
					// An old cut inside a history bucket needs the whole
					// bucket's detail to establish coverage through the cut.
					coverageEnd = bucket.Add(eventstore.HistoryBucket)
				}
				history, err := store.UsageBefore(mctx, custID, inv.Currency, pStart, coverageEnd)
				if err != nil {
					return err
				}
				insufficientDetail = !ledger.BackfillDetailCovers(pStart, pEnd, coverageEnd, rawEvents, history, billedLines)
				rawEvents = slices.DeleteFunc(rawEvents, func(ev eventstore.UsageEvent) bool {
					return !ev.OccurredAt.Before(pEnd)
				})
			}

			var expectedAmount int64
			var expectedLines []ledger.BackfillRatedLine
			staged := bucket.stagedEvents
			if insufficientDetail {
				staged = nil
			} else {
				expectedAmount, expectedLines, err = ledgerSvc.ReRatePeriodEvents(
					ctx, q, merchantID, inv.CustomerID, inv.Currency, pStart, pEnd, rawEvents, rolledUp, staged,
				)
				if err != nil {
					return err
				}
			}
			diffLines, baseBilled, err := buildDiffLines(ctx, q, merchantID, billedLines, expectedLines)
			if err != nil {
				return err
			}
			priorApplied, err := q.SumAppliedBackfillDiffsForInvoice(ctx, gen.SumAppliedBackfillDiffsForInvoiceParams{
				MerchantID:      merchantID,
				TargetInvoiceID: inv.ID,
			})
			if err != nil {
				return err
			}
			billedAmount := baseBilled + priorApplied
			diffAmount := expectedAmount - billedAmount
			resolution := ClassifyBackfillDiffResolution(diffAmount)
			if insufficientDetail {
				resolution = billing.UsageBackfillDiffInsufficientDetail
				expectedAmount = billedAmount
				diffAmount = 0
				diffLines = []BackfillDiffLineStored{}
			}

			linesJSON, err := json.Marshal(diffLines)
			if err != nil {
				return err
			}
			if staged == nil {
				staged = []eventstore.UsageEvent{}
			}
			if len(staged) > 0 {
				customer, err := q.GetCustomer(ctx, gen.GetCustomerParams{MerchantID: merchantID, ID: inv.CustomerID})
				if err != nil {
					return err
				}
				if customer.ErasedAt != nil {
					for i := range staged {
						staged[i].Invoker = ""
						staged[i].Properties = ""
					}
				}
			}
			stagedJSON, err := json.Marshal(staged)
			if err != nil {
				return err
			}

			if _, err := q.InsertUsageBackfillDiff(ctx, gen.InsertUsageBackfillDiffParams{
				MerchantID:      merchantID,
				ID:              uuidutil.NewV7(),
				BackfillID:      jobID,
				CustomerID:      inv.CustomerID,
				Currency:        inv.Currency,
				PeriodStartsAt:  pStart,
				PeriodEndsAt:    pEnd,
				TargetInvoiceID: inv.ID,
				BilledAmount:    billedAmount,
				ExpectedAmount:  expectedAmount,
				DiffAmount:      diffAmount,
				Lines:           linesJSON,
				StagedEvents:    stagedJSON,
				Resolution:      string(resolution),
				CreatedAt:       now,
			}); err != nil {
				return err
			}

			canonicalDiffs = append(canonicalDiffs, BackfillDiffCanonical{
				CustomerID:      inv.CustomerID,
				Currency:        inv.Currency,
				PeriodStartsAt:  pStart,
				PeriodEndsAt:    pEnd,
				TargetInvoiceID: inv.ID,
				BilledAmount:    billedAmount,
				ExpectedAmount:  expectedAmount,
				DiffAmount:      diffAmount,
				Resolution:      string(resolution),
				Lines:           diffLines,
			})
		}

		openJSON, err := json.Marshal(openEvents)
		if err != nil {
			return err
		}
		diffDigest := ComputeBackfillDiffDigest(jobID, canonicalDiffs)
		parkedRow, err := q.ParkUsageBackfillJobPendingConfirmation(ctx, gen.ParkUsageBackfillJobPendingConfirmationParams{
			MerchantID:       merchantID,
			ID:               jobID,
			AcceptedCount:    int32(acceptedCount), // #nosec G115 -- bounded by UsageBackfillSyncLimit
			RefusedCount:     int32(refusedCount),  // #nosec G115 -- bounded by UsageBackfillSyncLimit
			RefusedDetails:   refusedJSON,
			DiffDigest:       diffDigest,
			OpenEventCount:   int32(len(openEvents)), // #nosec G115 -- bounded by UsageBackfillSyncLimit
			StagedOpenEvents: openJSON,
		})
		if err != nil {
			return err
		}
		out, err = backfillWithDiffsToPublic(ctx, q, reg, parkedRow)
		return err
	})
	if lockTimedOut(err) {
		return nil, false, errLockBudget
	}
	if err != nil {
		if keyPtr != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "usage_backfill_jobs_idempotency_key" {
				if existing, found, lookupErr := backfillByIdempotencyKey(ctx, s.DB.Gen(ctx), reg, merchantID, *keyPtr, digest); lookupErr == nil && found {
					return existing, true, nil
				} else if lookupErr != nil {
					return nil, false, lookupErr
				}
			}
		}
		return nil, false, err
	}
	return out, replayed, nil
}

// backfillPreviewBatchTx stages open events and groups closed events by issued invoice.
func (s Syncer) backfillPreviewBatchTx(
	ctx context.Context,
	q *gen.Queries,
	tx pgx.Tx,
	merchantID uuid.UUID,
	b *batch,
	closedBuckets map[closedPeriodKey]*closedPeriodBucket,
	openEvents *[]billing.UsageEvent,
) ([]billing.UsageEventRefusal, error) {
	store := s.DB.EventStore()
	if store == nil {
		return nil, eventstore.Required("usage")
	}

	type acctKey struct {
		customer uuid.UUID
		currency string
	}
	closedEnds := map[acctKey]time.Time{}
	hasClosed := map[acctKey]bool{}
	getClosedEnd := func(cid uuid.UUID, cur string) (time.Time, bool, error) {
		k := acctKey{cid, cur}
		if end, ok := closedEnds[k]; ok {
			return end, hasClosed[k], nil
		}
		end, ok, err := latestIssuedUsageEnd(ctx, q, merchantID, cid, cur)
		if err != nil {
			return time.Time{}, false, err
		}
		closedEnds[k] = end
		hasClosed[k] = ok
		return end, ok, nil
	}

	if err := inferUsageCurrencies(ctx, q, merchantID, b, s.Now()); err != nil {
		return nil, err
	}
	run := s.newIntake(ctx, q, tx, merchantID, s.Now(), b, uuid.Nil, EventsFailpointKind)
	ids := make([]uuid.UUID, len(b.events))
	first := map[uuid.UUID]int{}
	copyOf := map[int]int{}
	var probe []uuid.UUID
	for i := range b.events {
		ids[i] = run.eventID(i)
		if j, ok := first[ids[i]]; ok {
			copyOf[i] = j
			continue
		}
		first[ids[i]] = i
		probe = append(probe, ids[i])
	}

	realNow := time.Now() //openrails:clock event dedup retention uses wall clock
	stored, err := store.StoredSince(ctx, realNow.Add(-store.EventDedupKept()).UTC(), probe)
	if err != nil {
		return nil, err
	}

	var items []ledger.UsageItem
	var index []int
	for i, u := range b.events {
		if _, dup := copyOf[i]; dup {
			continue
		}
		if c, ok := stored[ids[i]]; ok {
			if c.Outcome == eventstore.UsageRefused {
				run.answer(i, storedRefusal(c.Refusal, i))
			}
			continue
		}
		if err := b.early[i]; err != nil {
			run.answer(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		item, err := run.usageItem(u)
		if err != nil {
			if _, coded := asCoded(err); !coded {
				return nil, err
			}
			run.answer(i, prefixParam(err, fmt.Sprintf("events[%d]", i)))
			continue
		}
		item.EventID, item.StreamID = ids[i], uuid.Nil
		items = append(items, item)
		index = append(index, i)
	}

	if len(items) > 0 {
		in, err := run.ledger.PrepareUsageTx(ctx, q, run.settled, items)
		if err != nil {
			return nil, err
		}
		var closedCheckErr error
		in.PartitionEvents(func(j int, ev *eventstore.UsageEvent) (bool, error) {
			if closedCheckErr != nil {
				return false, nil
			}
			end, ok, err := getClosedEnd(ev.CustomerID.UUID(), ev.Currency)
			if err != nil {
				closedCheckErr = err
				return false, nil
			}
			if !ok || (!ev.OccurredAt.Before(end) && !ev.PeriodStartsAt.Before(end)) {
				open := b.events[index[j]]
				open.CustomerKey = ""
				open.Timestamp = ev.OccurredAt
				*openEvents = append(*openEvents, open)
				return true, nil
			}
			// Closed period: resolve the covering issued usage invoice and stage.
			inv, err := q.FindClosedUsageInvoiceForInstant(ctx, gen.FindClosedUsageInvoiceForInstantParams{
				MerchantID: merchantID,
				CustomerID: ev.CustomerID.UUID(),
				Currency:   ev.Currency,
				At:         ev.OccurredAt.UTC(),
			})
			if errors.Is(err, pgx.ErrNoRows) {
				inv, err = q.FindClosedUsageInvoiceForInstant(ctx, gen.FindClosedUsageInvoiceForInstantParams{
					MerchantID: merchantID,
					CustomerID: ev.CustomerID.UUID(),
					Currency:   ev.Currency,
					At:         ev.PeriodStartsAt.UTC(),
				})
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return false, errUsagePeriodClosed("no non-void issued usage invoice covers the closed period for this event")
			}
			if err != nil {
				closedCheckErr = err
				return false, nil
			}
			k := closedPeriodKey{customerID: inv.CustomerID, currency: inv.Currency, targetInvoiceID: inv.ID}
			bucket := closedBuckets[k]
			if bucket == nil {
				bucket = &closedPeriodBucket{invoice: inv}
				closedBuckets[k] = bucket
			}
			staged := *ev
			if inv.PeriodStartsAt != nil {
				staged.PeriodStartsAt = inv.PeriodStartsAt.UTC()
			}
			if inv.PeriodEndsAt != nil {
				staged.PeriodEndsAt = inv.PeriodEndsAt.UTC()
			}
			bucket.stagedEvents = append(bucket.stagedEvents, staged)
			return true, nil
		})
		if closedCheckErr != nil {
			return nil, closedCheckErr
		}
		for j, res := range in.Results {
			if res.Err == nil {
				continue
			}
			if _, coded := asCoded(res.Err); !coded {
				return nil, res.Err
			}
			run.answer(index[j], prefixParam(res.Err, fmt.Sprintf("events[%d]", index[j])))
		}
	}

	run.answerCopies(copyOf)
	if err := run.withinTimeout(); err != nil {
		return nil, err
	}

	slices.SortFunc(run.refused, func(a, b billing.UsageEventRefusal) int { return cmp.Compare(a.Index, b.Index) })
	return run.refused, nil
}
