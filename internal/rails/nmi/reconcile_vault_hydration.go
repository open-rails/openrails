package nmi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
	"github.com/open-rails/openrails/internal/subscriptionlog"
)

// nmiVaultHydrationRunPages bounds how many GET /v5/customers pages one
// background hydration step streams before handing off its cursor to the next
// River job turn (50 pages * 100 vaults/page = 5,000 vaults per step, while
// peak memory remains O(100) per page).
const nmiVaultHydrationRunPages = 50

// StepVaultHydration streams up to nmiVaultHydrationRunPages pages of NMI's
// GET /v5/customers starting at cursor, hydrating missing payment method card
// metadata under FillMissingOnly and linking unambiguous vault records onto
// live card subscriptions with bounded O(page_size) memory. When advisory is
// true, no local database mutations are executed.
func StepVaultHydration(ctx context.Context, d *db.DB, client *nmiint.NMIClient, merchantID, psp uuid.UUID, cursor string, advisory bool, now time.Time) (reconcile.VaultHydrationResult, error) {
	return stepVaultHydrationPages(ctx, d, client, merchantID, psp, cursor, nmiVaultHydrationRunPages, advisory, now)
}

func stepVaultHydrationPages(ctx context.Context, d *db.DB, client *nmiint.NMIClient, merchantID, psp uuid.UUID, cursor string, maxPages int, advisory bool, now time.Time) (reconcile.VaultHydrationResult, error) {
	var res reconcile.VaultHydrationResult
	if client == nil || d == nil {
		return res, nil
	}
	now = now.UTC().Truncate(time.Second)
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	nextCursor, hasMore, err := client.PageCustomersFrom(nmiint.Bulk(ctx), cursor, maxPages, func(page []nmiint.V5Customer) error {
		hydrated, linked, err := hydrateVaultPage(mctx, d, merchantID, psp, page, advisory, now)
		if err != nil {
			return err
		}
		res.Pages++
		res.VaultsSeen += len(page)
		res.MethodsHydrated += hydrated
		res.SubscriptionsLinked += linked
		return nil
	})
	res.NextCursor = nextCursor
	res.HasMore = hasMore
	if err != nil {
		return res, fmt.Errorf("nmi vault hydration: %w", err)
	}
	if !advisory && !res.HasMore {
		if _, err := VerifyUnverifiedPaymentMethods(mctx, d, client, merchantID, psp, nmiUnverifiedMethodBatchLimit, now); err != nil {
			return res, fmt.Errorf("nmi verify unverified payment methods: %w", err)
		}
	}
	if d.Log != nil {
		d.Log.InfoContext(ctx, "psp vault hydration: NMI step",
			"psp_id", psp, "pages", res.Pages, "vaults", res.VaultsSeen,
			"methods_hydrated", res.MethodsHydrated, "subscriptions_linked", res.SubscriptionsLinked,
			"has_more", res.HasMore, "advisory", advisory)
	}
	return res, nil
}

func hydrateVaultPage(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, page []nmiint.V5Customer, advisory bool, now time.Time) (hydrated, linked int, err error) {
	if len(page) == 0 {
		return 0, 0, nil
	}
	cardsByVault := make(map[string][]vaultCard, len(page))
	vaultIDs := make([]string, 0, len(page))
	for _, c := range page {
		vaultID := strings.TrimSpace(c.ID)
		if vaultID == "" {
			continue
		}
		if _, seen := cardsByVault[vaultID]; !seen {
			vaultIDs = append(vaultIDs, vaultID)
		}
		cardsByVault[vaultID] = vaultCardsOf(c)
	}
	if len(vaultIDs) == 0 {
		return 0, 0, nil
	}

	q := d.Gen(ctx)
	writer := &reconcile.PGLocalWriter{DB: d, Now: func() time.Time { return now }}

	// Step 1: Hydrate missing card/vault metadata on existing payment_methods
	// rows for this page's vaults under FillMissingOnly (never overwrites
	// non-empty fields, never stitches contradicting card metadata, and never
	// hydrates removed or unreferenced non-active rows).
	methods, err := q.ListVaultPaymentMethodsByRefs(ctx, gen.ListVaultPaymentMethodsByRefsParams{
		MerchantID:       merchantID,
		PspID:            psp,
		RailCustomerRefs: vaultIDs,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("load vault payment methods: %w", err)
	}
	methodsByVault := make(map[string][]gen.BillingPaymentMethod, len(vaultIDs))
	methodRefExists := make(map[[2]string]bool, len(methods))
	for _, pm := range methods {
		vault := strings.TrimSpace(models.DerefStr(pm.RailCustomerRef))
		methodsByVault[vault] = append(methodsByVault[vault], pm)
		if ref := strings.TrimSpace(models.DerefStr(pm.RailMethodRef)); ref != "" {
			methodRefExists[[2]string{vault, ref}] = true
		}
	}
	for vault, list := range methodsByVault {
		cards := cardsByVault[vault]
		for i := range list {
			pm := list[i]
			if pm.Status == payments.CardStatusRemoved {
				continue
			}
			if pm.Status != payments.CardStatusActive && strings.TrimSpace(models.DerefStr(pm.RailMethodRef)) == "" {
				continue
			}
			held := matchVaultCardForHydration(pm, cards)
			if held == nil || !held.Complete {
				if held == nil {
					ok, herr := hydratePaymentMethodFromPayments(ctx, d, merchantID, pm, advisory, now)
					if herr != nil {
						return hydrated, linked, fmt.Errorf("hydrate unconfirmed payment method %s from payments: %w", pm.ID, herr)
					}
					if ok {
						hydrated++
					}
				}
				if !advisory && models.NormalizeSyncStatus(pm.SyncStatus) == models.SyncStatusUnverified {
					if _, err := payments.MarkPaymentMethodUnconfirmed(ctx, q, merchantID, pm.ID, now); err != nil {
						return hydrated, linked, fmt.Errorf("mark payment method %s unconfirmed: %w", pm.ID, err)
					}
				}
				continue
			}
			if cardMetadataContradicts(pm, held.Card) {
				if !advisory && models.NormalizeSyncStatus(pm.SyncStatus) == models.SyncStatusVerified {
					if _, err := payments.MarkPaymentMethodUnconfirmed(ctx, q, merchantID, pm.ID, now); err != nil {
						return hydrated, linked, fmt.Errorf("mark payment method %s unconfirmed: %w", pm.ID, err)
					}
				}
				continue
			}
			missingBrand := pm.Status == payments.CardStatusActive && strings.TrimSpace(models.DerefStr(pm.CardBrand)) == "" && strings.TrimSpace(held.Card.Brand) != ""
			missingLast4 := strings.TrimSpace(models.DerefStr(pm.CardLast4)) == "" && strings.TrimSpace(held.Card.Last4) != ""
			missingExp := pm.CardExpMonth == nil && pm.CardExpYear == nil && held.Card.ExpMonth >= 1 && held.Card.ExpMonth <= 12 && held.Card.ExpYear >= 2000
			missingMethodRef := ""
			if pm.Status == payments.CardStatusActive && strings.TrimSpace(models.DerefStr(pm.RailMethodRef)) == "" && held.BillingID != "" && !methodRefExists[[2]string{vault, held.BillingID}] {
				missingMethodRef = held.BillingID
			}
			if !missingBrand && !missingLast4 && !missingExp && missingMethodRef == "" {
				if !advisory && models.NormalizeSyncStatus(pm.SyncStatus) != models.SyncStatusVerified {
					if _, err := payments.MarkPaymentMethodVerified(ctx, q, merchantID, pm.ID, now); err != nil {
						return hydrated, linked, fmt.Errorf("mark payment method %s verified: %w", pm.ID, err)
					}
				}
				continue
			}
			if advisory {
				hydrated++
				continue
			}
			changed, err := writer.AdoptPaymentMethod(ctx, reconcile.AdoptPaymentMethodAction{
				PaymentMethodID: pm.ID,
				Card:            held.Card,
				RailMethodRef:   missingMethodRef,
				FillMissingOnly: true,
			})
			if err != nil {
				return hydrated, linked, fmt.Errorf("hydrate payment method %s: %w", pm.ID, err)
			}
			if changed {
				hydrated++
				if missingMethodRef != "" {
					methodRefExists[[2]string{vault, missingMethodRef}] = true
					ref := missingMethodRef
					list[i].RailMethodRef = &ref
				}
			}
		}
	}

	// Step 2: Link payment_method_id onto live NMI card subscriptions. Prefer
	// provider_schedules.remote_customer_ref so multi-vault customers still
	// link each subscription to its exact schedule vault; fall back to the
	// customer's sole unambiguous PSP vault only when no schedule vault is set.
	ownerRows, err := q.ListPSPVaultCustomers(ctx, gen.ListPSPVaultCustomersParams{
		MerchantID: merchantID,
		PspID:      psp,
		Vaults:     vaultIDs,
	})
	if err != nil {
		return hydrated, linked, fmt.Errorf("load vault owners: %w", err)
	}
	ownersByVault := make(map[string][]uuid.UUID, len(vaultIDs))
	ownerSeen := make(map[[2]string]bool, len(ownerRows))
	for _, r := range ownerRows {
		vault := strings.TrimSpace(r.Vault)
		if vault == "" || r.CustomerID == uuid.Nil {
			continue
		}
		key := [2]string{vault, r.CustomerID.String()}
		if ownerSeen[key] {
			continue
		}
		ownerSeen[key] = true
		ownersByVault[vault] = append(ownersByVault[vault], r.CustomerID)
	}

	eligibleVaultOwner := make(map[string]uuid.UUID, len(vaultIDs))
	pageVaultsByCustomer := make(map[uuid.UUID][]string, len(vaultIDs))
	var customerOrder []uuid.UUID
	seenCustomer := make(map[uuid.UUID]bool, len(vaultIDs))
	for _, vault := range vaultIDs {
		owners := ownersByVault[vault]
		if len(owners) != 1 {
			continue
		}
		primary := primaryCard(cardsByVault[vault])
		if primary == nil || !primary.Complete {
			continue
		}
		cid := owners[0]
		eligibleVaultOwner[vault] = cid
		pageVaultsByCustomer[cid] = append(pageVaultsByCustomer[cid], vault)
		if !seenCustomer[cid] {
			seenCustomer[cid] = true
			customerOrder = append(customerOrder, cid)
		}
	}
	if len(customerOrder) == 0 {
		return hydrated, linked, nil
	}

	unlinkedSubs, err := q.ListUnlinkedLivePSPSubscriptions(ctx, gen.ListUnlinkedLivePSPSubscriptionsParams{
		MerchantID:  merchantID,
		PspID:       psp,
		CustomerIds: customerOrder,
	})
	if err != nil {
		return hydrated, linked, fmt.Errorf("load unlinked live subscriptions: %w", err)
	}
	if len(unlinkedSubs) == 0 {
		return hydrated, linked, nil
	}

	unlinkedSubIDs := make([]uuid.UUID, 0, len(unlinkedSubs))
	unlinkedCustomers := make([]uuid.UUID, 0, len(unlinkedSubs))
	seenUnlinkedCust := make(map[uuid.UUID]bool, len(unlinkedSubs))
	for _, s := range unlinkedSubs {
		unlinkedSubIDs = append(unlinkedSubIDs, s.ID)
		if !seenUnlinkedCust[s.CustomerID] {
			seenUnlinkedCust[s.CustomerID] = true
			unlinkedCustomers = append(unlinkedCustomers, s.CustomerID)
		}
	}

	scheduleVaultBySub, err := loadSubscriptionScheduleVaults(ctx, d, merchantID, psp, unlinkedSubIDs)
	if err != nil {
		return hydrated, linked, fmt.Errorf("load subscription schedule vaults: %w", err)
	}

	custVaultRows, err := q.ListCustomerPSPVaults(ctx, gen.ListCustomerPSPVaultsParams{
		MerchantID:  merchantID,
		PspID:       psp,
		CustomerIds: unlinkedCustomers,
	})
	if err != nil {
		return hydrated, linked, fmt.Errorf("load customer vaults: %w", err)
	}
	vaultsByCustomer := make(map[uuid.UUID][]string, len(unlinkedCustomers))
	for _, r := range custVaultRows {
		if v := strings.TrimSpace(r.Vault); v != "" {
			vaultsByCustomer[r.CustomerID] = append(vaultsByCustomer[r.CustomerID], v)
		}
	}

	type customerVaultKey struct {
		customerID uuid.UUID
		vault      string
	}
	subsByTarget := make(map[customerVaultKey][]uuid.UUID)
	var targetOrder []customerVaultKey
	for _, s := range unlinkedSubs {
		var targetVault string
		if schedVault := scheduleVaultBySub[s.ID]; schedVault != "" {
			if eligibleVaultOwner[schedVault] == s.CustomerID {
				targetVault = schedVault
			}
		} else {
			vaults := vaultsByCustomer[s.CustomerID]
			pageVaults := pageVaultsByCustomer[s.CustomerID]
			if len(vaults) == 1 && len(pageVaults) == 1 && vaults[0] == pageVaults[0] {
				targetVault = vaults[0]
			}
		}
		if targetVault == "" {
			continue
		}
		key := customerVaultKey{customerID: s.CustomerID, vault: targetVault}
		if _, seen := subsByTarget[key]; !seen {
			targetOrder = append(targetOrder, key)
		}
		subsByTarget[key] = append(subsByTarget[key], s.ID)
	}

	for _, key := range targetOrder {
		subIDs := subsByTarget[key]
		primary := primaryCard(cardsByVault[key.vault])
		if primary == nil || !primary.Complete {
			continue
		}
		existingID, blocked := resolveLinkableVaultMethod(methodsByVault[key.vault], key.customerID, primary.BillingID)
		if blocked {
			continue
		}
		if advisory {
			linked += len(subIDs)
			continue
		}
		n, err := linkUnambiguousVaultSubscriptions(ctx, d, merchantID, psp, key.customerID, key.vault, *primary, existingID, subIDs, now)
		if err != nil {
			return hydrated, linked, err
		}
		linked += n
	}
	return hydrated, linked, nil
}

func loadSubscriptionScheduleVaults(ctx context.Context, d *db.DB, merchantID, psp uuid.UUID, subIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	out := make(map[uuid.UUID]string, len(subIDs))
	if len(subIDs) == 0 {
		return out, nil
	}
	rows, err := d.Qx(ctx).Query(ctx,
		`SELECT s.id, ps.remote_customer_ref
		 FROM billing.subscriptions s
		 JOIN billing.provider_schedules ps
		   ON ps.merchant_id = s.merchant_id
		  AND ps.psp_id = s.psp_id
		  AND ps.rail = s.rail
		  AND ps.rail_subscription_key = s.rail_subscription_key
		 WHERE s.merchant_id = $1::uuid
		   AND s.psp_id = $2::uuid
		   AND s.id = ANY($3::uuid[])
		   AND ps.remote_customer_ref IS NOT NULL`,
		merchantID, psp, subIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var ref string
		if err := rows.Scan(&id, &ref); err != nil {
			return nil, err
		}
		if trimmed := strings.TrimSpace(ref); trimmed != "" {
			out[id] = trimmed
		}
	}
	return out, rows.Err()
}

// hydratePaymentMethodFromPayments performs FillMissingOnly hydration of blank
// card_brand / card_last4 on an unconfirmed or deleted-vault payment method
// from the latest settled billing.payments row referencing pm.ID, while
// preserving sync_status (never promoting unconfirmed methods to verified).
func hydratePaymentMethodFromPayments(ctx context.Context, d *db.DB, merchantID uuid.UUID, pm gen.BillingPaymentMethod, advisory bool, now time.Time) (bool, error) {
	if pm.Status == payments.CardStatusRemoved {
		return false, nil
	}
	if pm.Status != payments.CardStatusActive && strings.TrimSpace(models.DerefStr(pm.RailMethodRef)) == "" {
		return false, nil
	}
	needBrand := pm.Status == payments.CardStatusActive && strings.TrimSpace(models.DerefStr(pm.CardBrand)) == ""
	needLast4 := strings.TrimSpace(models.DerefStr(pm.CardLast4)) == ""
	if !needBrand && !needLast4 {
		return false, nil
	}
	var payBrandPtr, payLast4Ptr *string
	err := d.Qx(ctx).QueryRow(ctx,
		`SELECT card_brand, card_last4
		 FROM billing.payments
		 WHERE merchant_id = $1::uuid
		   AND payment_method_id = $2::uuid
		   AND reversal_kind IS NULL
		   AND amount > 0
		   AND deleted_at IS NULL
		   AND (card_brand IS NOT NULL OR card_last4 IS NOT NULL)
		 ORDER BY occurred_at DESC, id DESC
		 LIMIT 1`,
		merchantID, pm.ID,
	).Scan(&payBrandPtr, &payLast4Ptr)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	payBrand := strings.TrimSpace(models.DerefStr(payBrandPtr))
	payLast4 := strings.TrimSpace(models.DerefStr(payLast4Ptr))
	cand := models.Card{Brand: payBrand, Last4: payLast4}
	if cardMetadataContradicts(pm, cand) {
		return false, nil
	}
	fillBrand := ""
	if needBrand && payBrand != "" {
		fillBrand = payBrand
	}
	fillLast4 := ""
	if needLast4 && payLast4 != "" {
		fillLast4 = payLast4
	}
	if fillBrand == "" && fillLast4 == "" {
		return false, nil
	}
	if advisory {
		return true, nil
	}
	changed := false
	err = d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txq := d.NewWithPgxTx(tx).Gen(ctx)
		locked, err := txq.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{
			MerchantID: merchantID,
			ID:         pm.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if locked.Status == payments.CardStatusRemoved || cardMetadataContradicts(locked, cand) {
			return nil
		}
		var fill models.Card
		if locked.Status == payments.CardStatusActive && strings.TrimSpace(models.DerefStr(locked.CardBrand)) == "" && payBrand != "" {
			fill.Brand = payBrand
		}
		if strings.TrimSpace(models.DerefStr(locked.CardLast4)) == "" && payLast4 != "" {
			fill.Last4 = payLast4
		}
		if fill.Brand == "" && fill.Last4 == "" {
			return nil
		}
		if locked.Status == payments.CardStatusActive {
			life, err := payments.ApplyCardLifecycle(ctx, txq, payments.CardEvent{
				MerchantID:      merchantID,
				PaymentMethodID: locked.ID,
				Source:          payments.SourceProviderRead,
				Card:            payments.Card{Card: fill},
				At:              now,
			})
			if err != nil {
				return err
			}
			changed = life.Change != ""
			return nil
		}
		if fill.Last4 == "" {
			return nil
		}
		_, last4, _, _ := fill.Columns()
		n, err := txq.ReconcileAdoptPaymentMethod(ctx, gen.ReconcileAdoptPaymentMethodParams{
			CardLast4:  last4,
			ID:         locked.ID,
			MerchantID: merchantID,
		})
		if err != nil {
			return err
		}
		changed = n > 0
		return nil
	})
	return changed, err
}

// matchVaultCardForHydration resolves the NMI billing card corresponding to pm.
// When pm carries a rail_method_ref it matches strictly by billing id. When
// rail_method_ref is empty and the vault holds multiple billing entries while
// pm already states a last4, it matches only a unique card (or the primary
// card) with that same last4 so metadata from a different card is never fused.
func matchVaultCardForHydration(pm gen.BillingPaymentMethod, cards []vaultCard) *vaultCard {
	if ref := strings.TrimSpace(models.DerefStr(pm.RailMethodRef)); ref != "" {
		for i := range cards {
			if cards[i].BillingID == ref {
				return &cards[i]
			}
		}
		return nil
	}
	localLast4 := strings.TrimSpace(models.DerefStr(pm.CardLast4))
	if localLast4 != "" && len(cards) > 1 {
		var matched *vaultCard
		matches := 0
		for i := range cards {
			if strings.TrimSpace(cards[i].Card.Last4) == localLast4 {
				matched = &cards[i]
				matches++
			}
		}
		if matches == 1 {
			return matched
		}
		if p := primaryCard(cards); p != nil && strings.TrimSpace(p.Card.Last4) == localLast4 {
			return p
		}
		return nil
	}
	return primaryCard(cards)
}

// cardMetadataContradicts reports whether pm already states a last4 or expiry
// that disagrees with remote's card, preventing FillMissingOnly hydration from
// stitching fields from a rotated/different card onto pm.
func cardMetadataContradicts(pm gen.BillingPaymentMethod, remote models.Card) bool {
	localLast4 := strings.TrimSpace(models.DerefStr(pm.CardLast4))
	remoteLast4 := strings.TrimSpace(remote.Last4)
	if localLast4 != "" && remoteLast4 != "" && localLast4 != remoteLast4 {
		return true
	}
	if pm.CardExpMonth != nil && remote.ExpMonth >= 1 && remote.ExpMonth <= 12 && int(*pm.CardExpMonth) != remote.ExpMonth {
		return true
	}
	if pm.CardExpYear != nil && remote.ExpYear >= 2000 && int(*pm.CardExpYear) != remote.ExpYear {
		return true
	}
	return false
}

// resolveLinkableVaultMethod selects an existing active payment method on vault
// owned by customerID matching billingID (or a sole active method without a
// rail_method_ref). blocked=true indicates a non-active or foreign row already
// occupies (vault, billingID), so no new method may be created or linked.
func resolveLinkableVaultMethod(methods []gen.BillingPaymentMethod, customerID uuid.UUID, billingID string) (uuid.UUID, bool) {
	billingID = strings.TrimSpace(billingID)
	var unrefActive []uuid.UUID
	for _, m := range methods {
		ref := strings.TrimSpace(models.DerefStr(m.RailMethodRef))
		if ref == billingID {
			if m.CustomerID == customerID && m.Status == payments.CardStatusActive {
				return m.ID, false
			}
			return uuid.Nil, true
		}
		if ref == "" && m.CustomerID == customerID && m.Status == payments.CardStatusActive {
			unrefActive = append(unrefActive, m.ID)
		}
	}
	if len(unrefActive) == 1 {
		return unrefActive[0], false
	}
	return uuid.Nil, false
}

func isInstrumentUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "payment_methods_card_vault_instrument_key"
}

func linkUnambiguousVaultSubscriptions(ctx context.Context, d *db.DB, merchantID, psp, customerID uuid.UUID, vault string, primary vaultCard, existingID uuid.UUID, subIDs []uuid.UUID, now time.Time) (int, error) {
	linked := 0
	err := d.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := d.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: merchantID, ID: customerID}); err != nil {
			return err
		}
		if err := payments.LockNativeVault(ctx, q, merchantID, psp, vault); err != nil {
			return err
		}
		if err := payments.RequireNativeVaultAvailable(ctx, q, merchantID, psp, vault, primary.BillingID); err != nil {
			if errors.Is(err, payments.ErrPaymentMethodDeleteProcessing) || errors.Is(err, payments.ErrPaymentMethodDeleteUnsafe) {
				return nil
			}
			return err
		}
		pmID := existingID
		if pmID != uuid.Nil {
			full, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{
				MerchantID: merchantID,
				ID:         pmID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if full.CustomerID != customerID || full.Status != payments.CardStatusActive {
				return nil
			}
		} else {
			existing, err := q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
				MerchantID:      merchantID,
				PspID:           psp,
				RailCustomerRef: vault,
				RailMethodRef:   primary.BillingID,
			})
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				sp, spErr := tx.Begin(ctx)
				if spErr != nil {
					return spErr
				}
				pmID = uuidutil.NewV7()
				brand, last4, month, year := primary.Card.Columns()
				_, createErr := d.NewWithPgxTx(sp).Gen(ctx).CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
					ID:              pmID,
					MerchantID:      merchantID,
					CustomerID:      customerID,
					Rail:            string(models.RailNMI),
					RailCustomerRef: vault,
					RailMethodRef:   primary.BillingID,
					PspID:           &psp,
					CardBrand:       brand,
					CardLast4:       last4,
					CardExpMonth:    month,
					CardExpYear:     year,
					CreatedAt:       now,
					UpdatedAt:       now,
				})
				if isInstrumentUniqueViolation(createErr) {
					_ = sp.Rollback(ctx)
					reloaded, rErr := q.GetPaymentMethodByPSPRefs(ctx, gen.GetPaymentMethodByPSPRefsParams{
						MerchantID:      merchantID,
						PspID:           psp,
						RailCustomerRef: vault,
						RailMethodRef:   primary.BillingID,
					})
					if rErr != nil {
						return rErr
					}
					if reloaded.CustomerID != customerID {
						return nil
					}
					full, fErr := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: reloaded.ID})
					if fErr != nil || full.Status != payments.CardStatusActive {
						return fErr
					}
					pmID = full.ID
				} else if createErr != nil {
					_ = sp.Rollback(ctx)
					return createErr
				} else if cErr := sp.Commit(ctx); cErr != nil {
					return cErr
				}
			case err != nil:
				return err
			case existing.CustomerID != customerID:
				return nil
			default:
				full, err := q.GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: existing.ID})
				if err != nil || full.Status != payments.CardStatusActive {
					return err
				}
				pmID = full.ID
			}
		}
		for _, subID := range subIDs {
			updated, err := subscriptionlog.LinkHydratedPaymentMethod(ctx, q, subscriptionlog.By(ctx, ""), gen.LinkHydratedSubscriptionPaymentMethodParams{
				PaymentMethodID: pmID,
				ID:              subID,
				MerchantID:      merchantID,
				PspID:           psp,
				CustomerID:      customerID,
			})
			if err != nil {
				return err
			}
			linked += len(updated)
			if len(updated) > 0 {
				if mErr := reconcile.ReadRecurringAgreement(ctx, txdb, subID, nil, now); mErr != nil {
					if errors.Is(mErr, reconcile.ErrAgreementConflict) {
						if d.Log != nil {
							d.Log.WarnContext(ctx, "psp vault hydration: the schedule's recurring agreement was not recorded", "subscription_id", subID, "err", mErr)
						}
					} else {
						return mErr
					}
				}
			}
		}
		return nil
	})
	return linked, err
}

const nmiUnverifiedMethodBatchLimit = 200

// VerifyUnverifiedPaymentMethods re-pulls dirty (sync_status = 'unverified')
// NMI payment methods on psp directly from NMI's vault API via
// ListUnverifiedPaymentMethods, restoring PSP ground truth through
// ApplyCardLifecycle and transitioning each record to verified (or unconfirmed
// when the vault or matching billing entry is missing or ambiguous).
func VerifyUnverifiedPaymentMethods(ctx context.Context, d *db.DB, client *nmiint.NMIClient, merchantID, psp uuid.UUID, limit int32, now time.Time) (int, error) {
	if client == nil || d == nil {
		return 0, nil
	}
	now = now.UTC().Truncate(time.Second)
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))
	rows, err := d.Gen(mctx).ListUnverifiedPaymentMethods(mctx, gen.ListUnverifiedPaymentMethodsParams{
		MerchantID: merchantID,
		PspID:      psp,
		RowLimit:   limit,
	})
	if err != nil {
		return 0, fmt.Errorf("list unverified payment methods: %w", err)
	}
	var dirty, unconfirmed []gen.BillingPaymentMethod
	vaultOrder := make([]string, 0, len(rows))
	seenVault := make(map[string]bool, len(rows))
	for _, row := range rows {
		switch models.NormalizeSyncStatus(row.SyncStatus) {
		case models.SyncStatusUnverified:
			dirty = append(dirty, row)
			if vault := strings.TrimSpace(models.DerefStr(row.RailCustomerRef)); vault != "" && !seenVault[vault] {
				seenVault[vault] = true
				vaultOrder = append(vaultOrder, vault)
			}
		case models.SyncStatusUnconfirmed:
			unconfirmed = append(unconfirmed, row)
		}
	}
	for _, pm := range unconfirmed {
		if _, err := hydratePaymentMethodFromPayments(mctx, d, merchantID, pm, false, now); err != nil {
			return 0, fmt.Errorf("hydrate unconfirmed payment method %s from payments: %w", pm.ID, err)
		}
	}
	if len(dirty) == 0 {
		return 0, nil
	}
	fetched := make(map[string]*vaultRead, len(vaultOrder))
	for _, vault := range vaultOrder {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		customer, found, err := client.GetCustomer(nmiint.Bulk(ctx), vault)
		if err != nil {
			if shouldAbortRead(ctx, err) {
				return 0, fmt.Errorf("nmi vault verify: %w", err)
			}
			fetched[vault] = &vaultRead{err: err}
			continue
		}
		fetched[vault] = &vaultRead{cards: vaultCardsOf(customer), found: found}
	}

	verified := 0
	for _, pm := range dirty {
		vault := strings.TrimSpace(models.DerefStr(pm.RailCustomerRef))
		vr := fetched[vault]
		if vault == "" || vr == nil || vr.err != nil || !vr.found {
			if err := d.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := payments.MarkPaymentMethodUnconfirmed(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, pm.ID, now)
				return err
			}); err != nil {
				return verified, err
			}
			if vault != "" && vr != nil && vr.err == nil && !vr.found {
				if _, err := hydratePaymentMethodFromPayments(mctx, d, merchantID, pm, false, now); err != nil {
					return verified, err
				}
			}
			continue
		}
		held := matchVaultCardForVerify(pm, vr.cards)
		if held == nil || !held.Complete {
			if err := d.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				_, err := payments.MarkPaymentMethodUnconfirmed(ctx, d.NewWithPgxTx(tx).Gen(ctx), merchantID, pm.ID, now)
				return err
			}); err != nil {
				return verified, err
			}
			if held == nil {
				if _, err := hydratePaymentMethodFromPayments(mctx, d, merchantID, pm, false, now); err != nil {
					return verified, err
				}
			}
			continue
		}
		if err := d.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			txq := d.NewWithPgxTx(tx).Gen(ctx)
			card := payments.Card{Card: held.Card}
			if strings.TrimSpace(models.DerefStr(pm.RailMethodRef)) == "" && held.BillingID != "" {
				card.RailMethodRef = held.BillingID
			}
			if pm.Status == payments.CardStatusActive {
				sp, spErr := tx.Begin(ctx)
				if spErr != nil {
					return spErr
				}
				_, err := payments.ApplyCardLifecycle(ctx, d.NewWithPgxTx(sp).Gen(ctx), payments.CardEvent{
					MerchantID:      merchantID,
					PaymentMethodID: pm.ID,
					Source:          payments.SourceProviderRead,
					Card:            card,
					At:              now,
				})
				if isInstrumentUniqueViolation(err) {
					_ = sp.Rollback(ctx)
					card.RailMethodRef = ""
					if _, err := payments.ApplyCardLifecycle(ctx, txq, payments.CardEvent{
						MerchantID:      merchantID,
						PaymentMethodID: pm.ID,
						Source:          payments.SourceProviderRead,
						Card:            card,
						At:              now,
					}); err != nil {
						return err
					}
				} else if err != nil {
					_ = sp.Rollback(ctx)
					return err
				} else if cErr := sp.Commit(ctx); cErr != nil {
					return cErr
				}
			}
			_, err := payments.MarkPaymentMethodVerified(ctx, txq, merchantID, pm.ID, now)
			return err
		}); err != nil {
			return verified, err
		}
		verified++
	}
	return verified, nil
}

// matchVaultCardForVerify resolves the NMI billing card for a targeted
// verification read: by rail_method_ref when set, otherwise the primary card
// when unambiguous.
func matchVaultCardForVerify(pm gen.BillingPaymentMethod, cards []vaultCard) *vaultCard {
	if ref := strings.TrimSpace(models.DerefStr(pm.RailMethodRef)); ref != "" {
		for i := range cards {
			if cards[i].BillingID == ref {
				return &cards[i]
			}
		}
		return nil
	}
	return primaryCard(cards)
}
