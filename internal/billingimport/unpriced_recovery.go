package billingimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/findings"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	solanatokens "github.com/open-rails/openrails/internal/modules/solana/tokens"
	"github.com/open-rails/openrails/internal/reconcile"
)

// SolanaReader resolves a Solana PSP's RPC client and its network.
type SolanaReader interface {
	ResolvePSP(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) (*solanaint.RPCClient, string, error)
}

// usdDecimals are USD native units' decimals (micros).
const usdDecimals = 6

// saleClockSlack is how far a book's paid_at may be from the chain's block
// time and still date the same sale (legacy clocks run hours off).
const saleClockSlack = 24 * time.Hour

// RecoverUnpricedPurchases reads the named sales still without their amount
// from their rail, merchant-scoped. A USD sale its transaction paid in its
// Solana network's USDC took the transfer's quantity (USDC is USD 1:1, as
// OpenRails' own Solana rail bills it): the sale and its payment are recorded
// at that amount. Any other asset (SOL among them: no rate is read), a failed
// transaction or a sale of several lines stays unknown, its finding saying
// why. Failed reads are returned as one error, a count per cause, for a
// retry.
func RecoverUnpricedPurchases(ctx context.Context, database *db.DB, merchantID uuid.UUID, ids []uuid.UUID, solana SolanaReader, now time.Time) error {
	q := database.Gen(ctx)
	rows, err := q.ListUnpricedPurchases(ctx, gen.ListUnpricedPurchasesParams{MerchantID: merchantID, Ids: ids})
	if err != nil || len(rows) == 0 {
		return err
	}
	failed := failures.New("sales")
	for _, row := range rows {
		if row.Rail != string(models.RailSolana) {
			continue
		}
		if solana == nil {
			return errors.New("import recovery: no Solana reader is wired")
		}
		plan, reason, err := solanaSale(ctx, q, merchantID, row, solana)
		switch {
		case err != nil:
			failed.Add(row.SourceID, fmt.Errorf("solana read: %w", err))
			continue
		case reason != "":
			if err := noteUnpricedPurchase(ctx, q, merchantID, row, reason); err != nil {
				failed.Add(row.SourceID, fmt.Errorf("note: %w", err))
			}
			continue
		}
		err = database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := recordPurchase(ctx, database.NewWithPgxTx(tx), merchantID, plan, now)
			return err
		})
		if err != nil {
			failed.Add(row.SourceID, fmt.Errorf("record: %w", err))
		}
	}
	return failed.Err()
}

// solanaSale is an unpriced Solana sale as its transaction shows it, or why
// the chain gives no USD amount for it.
func solanaSale(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingUnpricedPurchase, solana SolanaReader) (plannedPurchase, string, error) {
	if row.Currency != "USD" {
		return plannedPurchase{}, "the sale is in " + row.Currency + ": only a USD sale takes a USDC quantity as its amount", nil
	}
	psp, err := q.GetPSP(ctx, gen.GetPSPParams{MerchantID: merchantID, ID: row.PspID})
	if err != nil {
		return plannedPurchase{}, "", err
	}
	client, network, err := solana.ResolvePSP(ctx, billing.MerchantID(merchantID), row.PspID)
	if err != nil {
		return plannedPurchase{}, "", err
	}
	transfer, err := reconcile.ReadSolanaTransfer(ctx, client, row.TransactionID, psp.AccountID)
	if errors.Is(err, reconcile.ErrNoSolanaTransfer) {
		return plannedPurchase{}, "the chain shows " + err.Error(), nil
	} else if err != nil {
		return plannedPurchase{}, "", err
	}
	usdc := solanatokens.Accepted(network)[solanatokens.USDC].Mint
	switch {
	case transfer.At != nil && (transfer.At.Sub(row.PaidAt) > saleClockSlack || row.PaidAt.Sub(*transfer.At) > saleClockSlack):
		return plannedPurchase{}, fmt.Sprintf("the chain dates the transaction %s, the book %s: not the sale's", transfer.At.Format(time.RFC3339), row.PaidAt.UTC().Format(time.RFC3339)), nil
	case transfer.Failed:
		return plannedPurchase{}, "the transaction failed on chain and paid nothing", nil
	case transfer.Mint == "":
		return plannedPurchase{}, fmt.Sprintf("the transaction paid %d lamports of SOL: a token quantity is no USD amount", transfer.BaseUnits), nil
	case transfer.Mint != usdc:
		return plannedPurchase{}, fmt.Sprintf("the transaction paid %d base units of mint %s, not %s USDC: no USD amount", transfer.BaseUnits, transfer.Mint, network), nil
	}
	amount, ok := toUSDMicros(transfer.BaseUnits, transfer.Decimals)
	if !ok {
		return plannedPurchase{}, fmt.Sprintf("%d USDC base units at %d decimals are no whole USD micro", transfer.BaseUnits, transfer.Decimals), nil
	}
	settlement := &DeclaredSettlement{Asset: solanatokens.USDC, Quantity: strconv.FormatUint(transfer.BaseUnits, 10), FromWallet: transfer.From, ToWallet: psp.AccountID}
	return unpricedPlan(ctx, q, merchantID, row, amount, settlement)
}

// toUSDMicros is a USDC quantity in USD native units, exact or refused.
func toUSDMicros(base uint64, decimals int) (int64, bool) {
	if decimals < 0 || decimals > 18 || base > math.MaxInt64 {
		return 0, false
	}
	n := int64(base)
	for d := decimals; d < usdDecimals; d++ {
		if n > math.MaxInt64/10 {
			return 0, false
		}
		n *= 10
	}
	for d := decimals; d > usdDecimals; d-- {
		if n%10 != 0 {
			return 0, false
		}
		n /= 10
	}
	return n, n > 0
}

// unpricedPlan is an unpriced sale at amount: one line takes it all; how
// several lines split it is not on the chain.
func unpricedPlan(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingUnpricedPurchase, amount int64, settlement *DeclaredSettlement) (plannedPurchase, string, error) {
	var lines []unpricedLine
	if err := json.Unmarshal(row.Lines, &lines); err != nil {
		return plannedPurchase{}, "", err
	}
	if len(lines) != 1 {
		return plannedPurchase{}, fmt.Sprintf("the chain gives the sale's total, not how its %d lines split it", len(lines)), nil
	}
	l := lines[0]
	seats := int64(1)
	if l.Quantity != nil {
		seats = int64(*l.Quantity)
	}
	if seats < 1 || amount%seats != 0 {
		return plannedPurchase{}, "the chain's total is no whole unit amount for the line's quantity", nil
	}
	product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: merchantID, ID: l.ProductID})
	if err != nil {
		return plannedPurchase{}, "", err
	}
	// A line sold at no recorded price lists at what it took.
	list, line := amount, plannedLine{product: product, quantity: l.Quantity, unit: amount / seats, amount: amount, description: l.Description, accessEnds: l.AccessEndsAt}
	if l.PriceID != nil {
		price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: merchantID, ID: *l.PriceID})
		if err != nil {
			return plannedPurchase{}, "", err
		}
		var ok bool
		if list, ok = mulAdd(0, price.Amount, seats); !ok || price.Currency != row.Currency {
			return plannedPurchase{}, fmt.Sprintf("price %s does not bill the sale's %s", price.PublicID, row.Currency), nil
		}
		line.price = &price
	}
	decl := DeclaredPurchase{SourceID: row.SourceID, Customer: billing.CustomerID(row.CustomerID), Rail: billing.Rail(row.Rail), TransactionID: row.TransactionID,
		Currency: catalog.Currency(row.Currency), Amount: &amount, PaidAt: row.PaidAt, Settlement: settlement, Evidence: row.Evidence}
	return plannedPurchase{decl: decl, psp: row.PspID, currency: row.Currency, amount: amount, listAmount: list, lines: []plannedLine{line}}, "", nil
}

// noteUnpricedPurchase records on a sale's open finding why its rail did
// not give its amount.
func noteUnpricedPurchase(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, row gen.BillingUnpricedPurchase, reason string) error {
	evidence, _ := json.Marshal(map[string]any{"source_id": row.SourceID, "psp_id": billing.PSPID(row.PspID).String(), "rail": row.Rail,
		"transaction_id": row.TransactionID, "currency": row.Currency, "paid_at": row.PaidAt.UTC().Format(time.RFC3339), "chain": reason})
	action := "Declared sale " + row.SourceID + " has no recorded amount, and its rail did not give it (" + reason + "): its access is granted, and revenue and cash leave it out. A later import stating its amount records it."
	_, err := findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID,
		FindingType: FindingPurchaseAmountUnknown, SubjectKey: "purchase:" + row.SourceID, Status: "requires_review",
		RecommendedAction: &action, Evidence: evidence})
	return err
}
