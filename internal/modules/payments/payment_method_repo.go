package payments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/pagination"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

type PaymentMethodRepo struct {
	db *db.DB
}

func NewPaymentMethodRepo(d *db.DB) *PaymentMethodRepo { return &PaymentMethodRepo{db: d} }

func (r *PaymentMethodRepo) Create(ctx context.Context, m *models.PaymentMethod) error {
	if isNeutralVault(m) || !strings.EqualFold(strings.TrimSpace(string(m.Rail)), "nmi") {
		return r.create(ctx, m)
	}
	return r.createNMI(ctx, m, nil)
}

// CreateStored saves an NMI card its storing verification approved, with the
// card_on_file mandate that verification established, in one transaction.
func (r *PaymentMethodRepo) CreateStored(ctx context.Context, m *models.PaymentMethod, storing charge.Mandate, at time.Time) error {
	return r.createNMI(ctx, m, func(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
		_, err := CreateMandate(ctx, q, MandateAgreement{MerchantID: merchantID, CustomerID: m.CustomerID, PaymentMethodID: m.ID, PSPID: *m.PspID,
			Rail: string(m.Rail), Kind: charge.AgreementCardOnFile, Lineage: &storing, AcceptedAt: at})
		return err
	})
}

func (r *PaymentMethodRepo) createNMI(ctx context.Context, m *models.PaymentMethod, stored func(context.Context, *gen.Queries, uuid.UUID) error) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	psp, err := heldBy(ctx, m)
	if err != nil {
		return err
	}
	return r.db.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := r.db.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		if err := db.EnsureCustomerRow(ctx, d.Qx(ctx), mid.UUID(), m.CustomerID); err != nil {
			return err
		}
		if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: m.CustomerID}); err != nil {
			return err
		}
		if err := LockNativeVault(ctx, q, mid.UUID(), psp, m.RailCustomerRef); err != nil {
			return err
		}
		if err := RequireNativeVaultAvailable(ctx, q, mid.UUID(), psp, m.RailCustomerRef, m.RailMethodRef); err != nil {
			return err
		}
		if err := NewPaymentMethodRepo(d).create(ctx, m); err != nil || stored == nil {
			return err
		}
		return stored(ctx, q, mid.UUID())
	})
}

// isNeutralVault reports a card saved into a neutral vault; any other is saved
// into its PSP's own.
func isNeutralVault(m *models.PaymentMethod) bool {
	return m.Custodian != "" && !models.PSPVault(m.Custodian)
}

// heldBy is the PSP whose own vault holds the card: the method's own, else
// the request's.
func heldBy(ctx context.Context, m *models.PaymentMethod) (uuid.UUID, error) {
	if m.PspID != nil && *m.PspID != uuid.Nil {
		return *m.PspID, nil
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return uuid.Nil, fmt.Errorf("create payment method %s/%s: %w", m.Rail, m.RailCustomerRef, err)
	}
	return psp, nil
}

func (r *PaymentMethodRepo) create(ctx context.Context, m *models.PaymentMethod) error {
	details, err := models.BillingDetailsColumn(m.BillingDetails)
	if err != nil {
		return err
	}
	tid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	// The vault: a neutral one by its id, else the PSP's own by its PSP.
	var vault *uuid.UUID
	if isNeutralVault(m) {
		m.PspID = nil
		if m.CustodianID == uuid.Nil {
			m.CustodianID = db.CustodianIDFromContext(ctx)
		}
		if m.CustodianID == uuid.Nil {
			return fmt.Errorf("create payment method: no %s vault named", m.Custodian)
		}
		vault = &m.CustodianID
	} else {
		psp, err := heldBy(ctx, m)
		if err != nil {
			return err
		}
		m.PspID = &psp
	}
	brand, last4, month, year := m.Card.Columns()
	return db.Atomic(ctx, r.db.Gen(ctx), func(q *gen.Queries) error {
		if err := db.EnsureCustomerRowQ(ctx, q, tid.UUID(), m.CustomerID); err != nil {
			return err
		}
		held, err := q.CreatePaymentMethod(ctx, gen.CreatePaymentMethodParams{
			ID:              m.ID,
			MerchantID:      tid.UUID(),
			CustomerID:      m.CustomerID,
			Rail:            string(m.Rail),
			PspID:           m.PspID,
			RailCustomerRef: m.RailCustomerRef,
			RailMethodRef:   m.RailMethodRef,

			CardBrand:            brand,
			CardLast4:            last4,
			CardExpMonth:         month,
			CardExpYear:          year,
			BillingDetails:       details,
			CreatedAt:            m.CreatedAt,
			UpdatedAt:            m.UpdatedAt,
			CardVaultID:          vault,
			Fingerprint:          m.Fingerprint,
			NetworkTokenID:       m.NetworkTokenID,
			NetworkTokenStatus:   m.NetworkTokenStatus,
			NetworkTokenPar:      m.NetworkTokenPAR,
			NetworkTransactionID: normalize.OptionalString(m.NetworkTransactionID),
			ChargeVia:            m.ChargeVia, // "" -> 'pan_proxy'
			SetupRef:             normalize.OptionalString(m.SetupRef),
			SyncStatus:           string(m.SyncStatus),
			VaultEnvironment:     normalize.OptionalString(m.VaultEnvironment),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("create payment method: the merchant has no such vault: %w", ErrPSPUnavailable)
		}
		if err != nil {
			return err
		}
		m.Custodian, m.CustodianID = held.Custodian, held.CardVaultID
		m.VaultEnvironment = models.DerefStr(held.VaultEnvironment)
		m.SyncStatus = models.NormalizeSyncStatus(string(m.SyncStatus))
		// The status the row was stored with: active, or requires_action while
		// its setup awaits the customer.
		m.Status = CardStatusActive
		if m.SetupRef != "" {
			m.Status = CardStatusRequiresAction
			return nil
		}
		return hostevents.RecordPaymentMethod(ctx, q, tid.UUID(), billing.HostEventPaymentMethodAttached, billing.PaymentMethodHostEvent{
			PaymentMethodID: billing.PaymentMethodID(m.ID),
			CustomerID:      billing.CustomerID(m.CustomerID),
			Rail:            billing.Rail(m.Rail),
			Status:          m.Status,
			CardBrand:       models.DerefStr(brand),
			CardLast4:       models.DerefStr(last4),
			CardExpMonth:    month,
			CardExpYear:     year,
		}, held.CreatedAt, "payment_method.attached:"+m.ID.String())
	})
}

// attachPaymentMethodSubscriptions loads the subscriptions, with their
// products, of the supplied payment methods.
func (r *PaymentMethodRepo) attachPaymentMethodSubscriptions(ctx context.Context, methods []*models.PaymentMethod) error {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return queryScopeErr
	}

	if len(methods) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(methods))
	for _, m := range methods {
		ids = append(ids, m.ID)
	}
	q := r.db.Gen(ctx)
	paid, err := q.ListSubscriptionsPaidByMethods(ctx, gen.ListSubscriptionsPaidByMethodsParams{MerchantID: queryMerchant.UUID(), PaymentMethodIds: ids})
	if err != nil {
		return err
	}
	subs := make([]*models.Subscription, 0, len(paid))
	paidBy := make(map[uuid.UUID]uuid.UUID, len(paid))
	for _, row := range paid {
		sub, err := models.SubscriptionFromGen(row.BillingSubscription)
		if err != nil {
			return err
		}
		subs = append(subs, sub)
		paidBy[sub.ID] = row.PaidBy
	}

	productIDs := make([]uuid.UUID, 0, len(subs))
	seen := map[uuid.UUID]bool{}
	for _, s := range subs {
		if !seen[s.ProductID] {
			seen[s.ProductID] = true
			productIDs = append(productIDs, s.ProductID)
		}
	}
	products := map[uuid.UUID]*models.Product{}
	if len(productIDs) > 0 {
		rows, err := q.ListProductsByIDs(ctx, gen.ListProductsByIDsParams{MerchantID: queryMerchant.UUID(), Ids: productIDs})
		if err != nil {
			return err
		}
		loaded, err := models.ProductsFromGen(rows)
		if err != nil {
			return err
		}
		for _, p := range loaded {
			products[p.ID] = p
		}
	}

	byPM := map[uuid.UUID][]*models.Subscription{}
	for _, s := range subs {
		s.Product = products[s.ProductID]
		byPM[paidBy[s.ID]] = append(byPM[paidBy[s.ID]], s)
	}
	for _, m := range methods {
		m.Subscriptions = byPM[m.ID]
	}
	return nil
}

func (r *PaymentMethodRepo) GetByID(ctx context.Context, id uuid.UUID) (*models.PaymentMethod, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}

	row, err := r.db.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: queryMerchant.UUID(), ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("payment method %s: %w", id, ErrPaymentMethodNotFound)
		}
		return nil, err
	}
	pm, err := models.PaymentMethodFromGen(row)
	if err != nil {
		return nil, err
	}
	if err := r.attachPaymentMethodSubscriptions(ctx, []*models.PaymentMethod{pm}); err != nil {
		return nil, err
	}
	return pm, nil
}

// ListPage is one page of a customer's unerased methods, newest first.
func (r *PaymentMethodRepo) ListPage(ctx context.Context, customerID uuid.UUID, page billing.PageRequest) (billing.ListPage[*models.PaymentMethod], error) {
	return r.listPage(ctx, customerID, page, false)
}

// ListAllPage is one page of all a customer's methods for admin views,
// including erased cards, newest first.
func (r *PaymentMethodRepo) ListAllPage(ctx context.Context, customerID uuid.UUID, page billing.PageRequest) (billing.ListPage[*models.PaymentMethod], error) {
	return r.listPage(ctx, customerID, page, true)
}

func (r *PaymentMethodRepo) listPage(ctx context.Context, customerID uuid.UUID, page billing.PageRequest, includeErased bool) (billing.ListPage[*models.PaymentMethod], error) {
	if customerID == uuid.Nil {
		return billing.ListPage[*models.PaymentMethod]{}, errors.New("customer ID is required")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	limit, err := pagination.Limit(page)
	if err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	afterAt, afterID, err := pagination.After(page.Cursor)
	if err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	var rows []gen.BillingPaymentMethod
	if includeErased {
		rows, err = r.db.Gen(ctx).ListAllPaymentMethodsByCustomerPage(ctx, gen.ListAllPaymentMethodsByCustomerPageParams{
			MerchantID: mid.UUID(), CustomerID: customerID, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
		})
	} else {
		rows, err = r.db.Gen(ctx).ListPaymentMethodsByCustomerPage(ctx, gen.ListPaymentMethodsByCustomerPageParams{
			MerchantID: mid.UUID(), CustomerID: customerID, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
		})
	}
	if err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	methods, err := models.PaymentMethodsFromGen(rows)
	if err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	out := pagination.Cut(methods, limit, func(m *models.PaymentMethod) any { return pagination.TimeID{At: m.CreatedAt, ID: m.ID} })
	if err := r.attachPaymentMethodSubscriptions(ctx, out.Items); err != nil {
		return billing.ListPage[*models.PaymentMethod]{}, err
	}
	return out, nil
}

// ListByIDs reads a customer's named methods, newest first.
func (r *PaymentMethodRepo) ListByIDs(ctx context.Context, customerID uuid.UUID, ids []uuid.UUID) ([]*models.PaymentMethod, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := r.db.Gen(ctx).ListCustomerPaymentMethodsByIDs(ctx, gen.ListCustomerPaymentMethodsByIDsParams{MerchantID: mid.UUID(), CustomerID: customerID, Ids: ids})
	if err != nil {
		return nil, err
	}
	methods, err := models.PaymentMethodsFromGen(rows)
	if err != nil {
		return nil, err
	}
	return methods, r.attachPaymentMethodSubscriptions(ctx, methods)
}

func (r *PaymentMethodRepo) GetByRailMethodRefForPSP(ctx context.Context, rail string, pspID uuid.UUID, methodRef string) (*models.PaymentMethod, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	if pspID == uuid.Nil {
		return nil, db.ErrNoPSPInContext
	}
	row, err := r.db.Gen(ctx).GetPaymentMethodByRailMethodRefForPSP(ctx, gen.GetPaymentMethodByRailMethodRefForPSPParams{MerchantID: mid.UUID(),
		Rail:          rail,
		PspID:         pspID,
		RailMethodRef: methodRef,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPaymentMethodNotFound
		}
		return nil, err
	}
	return models.PaymentMethodFromGen(row)
}

// ValidatePaymentMethodOperation reads payment method id, refusing it unless
// it belongs to userID.
func (r *PaymentMethodRepo) ValidatePaymentMethodOperation(ctx context.Context, id uuid.UUID, userID string) (*models.PaymentMethod, error) {
	if id == uuid.Nil {
		return nil, errors.New("invalid payment method ID")
	}
	if userID == "" {
		return nil, errors.New("user ID is required")
	}
	paymentMethod, err := r.GetByID(ctx, id)
	if errors.Is(err, ErrPaymentMethodNotFound) {
		return nil, ErrPaymentMethodNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get payment method: %w", err)
	}
	exists, err := r.ExistsForUser(ctx, id, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to validate ownership: %w", err)
	}
	if !exists {
		return nil, ErrPaymentMethodAccessDenied
	}
	return paymentMethod, nil
}

func (r *PaymentMethodRepo) ExistsForUser(ctx context.Context, id uuid.UUID, userID string) (bool, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return false, queryScopeErr
	}

	tsid, err := db.ResolveCustomerID(userID)
	if err != nil {
		return false, err
	}
	count, err := r.db.Gen(ctx).CountPaymentMethodForUser(ctx, gen.CountPaymentMethodForUserParams{MerchantID: queryMerchant.UUID(),
		ID:         id,
		CustomerID: tsid,
	})
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// LatestCharges returns the last-charge health of each method, keyed by id,
// derived via the subscription link. Methods with no charge history are absent.
func (r *PaymentMethodRepo) LatestCharges(ctx context.Context, methods []*models.PaymentMethod) (map[uuid.UUID]models.PaymentMethodCharge, error) {
	queryMerchant, queryScopeErr := merchant.Require(ctx)
	if queryScopeErr != nil {
		return nil, queryScopeErr
	}
	ids := make([]uuid.UUID, 0, len(methods))
	for _, m := range methods {
		if m != nil {
			ids = append(ids, m.ID)
		}
	}
	out := make(map[uuid.UUID]models.PaymentMethodCharge, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := r.db.Gen(ctx).ListLatestChargeByPaymentMethodIDs(ctx, gen.ListLatestChargeByPaymentMethodIDsParams{MerchantID: queryMerchant.UUID(), Ids: ids})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.PaymentMethodID == nil {
			continue
		}
		status := "failed"
		if row.Outcome == "approved" {
			status = "succeeded"
		}
		out[*row.PaymentMethodID] = models.PaymentMethodCharge{LastChargedAt: row.AttemptedAt, Status: status}
	}
	return out, nil
}
