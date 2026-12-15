package nmi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/webhooks"
	"github.com/open-rails/openrails/internal/railresolve"
)

// acuAdvice maps NMI's Account Updater notices that carry no card.
var acuAdvice = map[string]payments.CardAdvice{
	EventTypeNMIACUClosedAccount:   payments.AdviceClosed,
	EventTypeNMIACUContactCustomer: payments.AdviceContactCardholder,
}

// handleACUEvent applies an NMI Account Updater summary to the stored cards
// it names, a vault's billing entry or the card a named schedule charges
// (for advice, only while the schedule still charges the card the notice
// names by last four), through ApplyCardLifecycle:
//   - updated: each named vault is read in its own job (NMICardUpdater) and
//     its cards take the details NMI now holds. A same-brand reissue wakes
//     the renewals waiting on the card; another brand holds its mandates for
//     the customer's consent;
//   - closed account: the card closes and its mandates end;
//   - contact customer: the customer is prompted, or, on a Mastercard card
//     (whose updater means a closed account by it), the card closes.
//
// Either way the subscriptions it pays wait for a card and are never
// canceled by it. A redelivered summary changes nothing.
func (s *NMIWebhookService) handleACUEvent(ctx context.Context) error {
	body, err := s.parseACUEventBody()
	if err != nil {
		return webhooks.MarkWebhookErrorNonRetryable(err)
	}
	if s.SubscriptionLifecycleService == nil {
		return fmt.Errorf("nmi account updater: no lifecycle service wired")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	psp, err := db.RequirePSPID(ctx)
	if err != nil {
		return err
	}
	entries := body.Entries()
	advice, isAdvice := acuAdvice[s.Data.EventType]
	cards, err := s.acuCards(ctx, mid.UUID(), psp, entries, isAdvice)
	if err != nil {
		return err
	}
	logger := s.Log.With("event_type", s.Data.EventType, "entries", len(entries), "methods", len(cards))
	if len(cards) == 0 {
		logger.InfoContext(ctx, "NMI account updater notice names no stored card here")
		return nil
	}
	now := s.now()
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		queued := map[string]bool{}
		for _, m := range cards {
			if isAdvice {
				ev := payments.CardEvent{MerchantID: mid.UUID(), PaymentMethodID: m.ID, Source: payments.SourceNMIACU, Advice: advice, At: now}
				if _, _, err := s.SubscriptionLifecycleService.ApplyCardLifecycle(ctx, d, ev); err != nil {
					return err
				}
				continue
			}
			vault := models.DerefStr(m.RailCustomerRef)
			if queued[vault] {
				continue
			}
			queued[vault] = true
			args := webhooks.NMICardUpdateArgs{MerchantID: mid.UUID(), PSPID: psp, Vault: vault, Notice: s.Data.EventID}
			opts := args.InsertOpts()
			if _, err := s.DB.InsertRiverJobTx(ctx, tx, args, &opts); err != nil {
				return fmt.Errorf("queue nmi card update: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	logger.InfoContext(ctx, "NMI account updater notice applied")
	return nil
}

// acuCards are the stored cards a summary's entries name, once each.
func (s *NMIWebhookService) acuCards(ctx context.Context, merchantID, psp uuid.UUID, entries []NMIACUEntry, advice bool) ([]gen.BillingPaymentMethod, error) {
	q := s.DB.Gen(ctx)
	seen := map[uuid.UUID]bool{}
	var out []gen.BillingPaymentMethod
	add := func(m gen.BillingPaymentMethod) {
		if !seen[m.ID] {
			seen[m.ID] = true
			out = append(out, m)
		}
	}
	vaults := map[string][]gen.BillingPaymentMethod{}
	for _, e := range entries {
		vault, billingID, schedule := e.CustomerVaultID.Trimmed(), e.BillingID.Trimmed(), e.SubscriptionID.Trimmed()
		if vault == "" {
			if schedule == "" {
				continue
			}
			m, ok, err := s.scheduleCard(ctx, merchantID, psp, schedule)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if advice {
				if noticeLast4, cardLast4 := maskedLast4(e.CCNumber.Trimmed()), models.DerefStr(m.CardLast4); noticeLast4 != "" && cardLast4 != "" && noticeLast4 != cardLast4 {
					s.Log.InfoContext(ctx, "NMI account updater advice names a card the schedule no longer charges", "schedule", schedule, "payment_method_id", m.ID)
					continue
				}
			}
			add(m)
			continue
		}
		methods, cached := vaults[vault]
		if !cached {
			var err error
			if methods, err = q.ListVaultPaymentMethods(ctx, gen.ListVaultPaymentMethodsParams{MerchantID: merchantID, PspID: psp, RailCustomerRef: vault}); err != nil {
				return nil, err
			}
			vaults[vault] = methods
		}
		for _, m := range methods {
			if ref := models.DerefStr(m.RailMethodRef); billingID == "" || ref == "" || ref == billingID {
				add(m)
			}
		}
	}
	return out, nil
}

// maskedLast4 is the last four digits of a masked card number, or "" when it
// does not end in four digits.
func maskedLast4(masked string) string {
	i := strings.LastIndexByte(masked, '*')
	if i < 0 {
		return ""
	}
	tail := masked[i+1:]
	if len(tail) != 4 {
		return ""
	}
	for j := 0; j < 4; j++ {
		if tail[j] < '0' || tail[j] > '9' {
			return ""
		}
	}
	return tail
}

// scheduleCard is the stored card an NMI schedule OpenRails holds charges,
// when the card is on a vault of this PSP.
func (s *NMIWebhookService) scheduleCard(ctx context.Context, merchantID, psp uuid.UUID, schedule string) (gen.BillingPaymentMethod, bool, error) {
	sub, err := subscriptions.NewSubscriptionRepo(s.DB).GetByPSPSubscriptionID(ctx, s.Rail, schedule)
	if db.IsNotFound(err) {
		return gen.BillingPaymentMethod{}, false, nil
	}
	if err != nil {
		return gen.BillingPaymentMethod{}, false, err
	}
	id, err := subscriptions.PaymentMethodOf(ctx, s.DB.Gen(ctx), sub)
	if err != nil || id == nil {
		return gen.BillingPaymentMethod{}, false, err
	}
	m, err := s.DB.Gen(ctx).GetPaymentMethodByID(ctx, gen.GetPaymentMethodByIDParams{MerchantID: merchantID, ID: *id})
	if db.IsNotFound(err) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	return m, m.Rail == s.Rail && m.PspID != nil && *m.PspID == psp && models.DerefStr(m.RailCustomerRef) != "", nil
}

// UpdaterVaultMissing is the card.missing subject of stored cards whose
// vault NMI's account updater named and NMI answers missing.
const UpdaterVaultMissing = "updater_vault"

// NMICardUpdater reads one vault an Account Updater summary named and gives
// each card OpenRails stores on it the details NMI now holds, through
// ApplyCardLifecycle: a reissued card wakes the renewals waiting on it.
type NMICardUpdater struct {
	DB        *db.DB
	Clock     clockwork.Clock
	NMI       NMIClientResolver
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Log       *slog.Logger
}

// Apply reads args' vault and applies it; ctx is the merchant's.
func (u *NMICardUpdater) Apply(ctx context.Context, args webhooks.NMICardUpdateArgs) error {
	if u.NMI == nil || u.Lifecycle == nil || u.Clock == nil {
		return errors.New("nmi card update: not wired")
	}
	ctx = db.WithPSPID(ctx, args.PSPID)
	methods, err := u.DB.Gen(ctx).ListVaultPaymentMethods(ctx, gen.ListVaultPaymentMethodsParams{MerchantID: args.MerchantID, PspID: args.PSPID, RailCustomerRef: args.Vault})
	if err != nil || len(methods) == 0 {
		return err
	}
	client, ok, err := u.NMI.ResolveNMIClient(ctx, args.MerchantID, &args.PSPID)
	if errors.Is(err, railresolve.ErrPSPArchived) {
		return nil
	}
	if err != nil || !ok || client == nil {
		return fmt.Errorf("nmi card update: client for %s unavailable: %w", args.PSPID, err)
	}
	customer, found, err := client.GetCustomer(ctx, args.Vault)
	if err != nil {
		return fmt.Errorf("nmi card update: read vault: %w", err)
	}
	logger := u.Log.With("vault_id", args.Vault, "notice", args.Notice)
	now := u.Clock.Now()
	return u.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := u.DB.NewWithPgxTx(tx)
		q := d.Gen(ctx)
		var missing []incidents.Item
		for _, m := range methods {
			current, err := q.GetPaymentMethodForUpdate(ctx, gen.GetPaymentMethodForUpdateParams{MerchantID: args.MerchantID, ID: m.ID})
			if db.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			matches, err := checkUpdaterSnapshot(m, current)
			if err != nil {
				return err
			}
			if !matches {
				continue
			}
			if !found {
				missing = append(missing, incidents.Item{Key: m.ID.String()})
				continue
			}
			card, err := NMIVaultCard(customer, models.DerefStr(m.RailMethodRef))
			if err != nil {
				logger.WarnContext(ctx, "NMI account updater: the vault no longer holds this card as stored", logx.Err(err), "payment_method_id", m.ID)
				continue
			}
			ev := payments.CardEvent{MerchantID: args.MerchantID, PaymentMethodID: m.ID, Source: payments.SourceNMIACU, Card: payments.Card{Card: card}, At: now}
			if _, _, err := u.Lifecycle.ApplyCardLifecycle(ctx, d, ev); err != nil {
				return err
			}
		}
		if len(missing) != 0 {
			logger.WarnContext(ctx, "NMI account updater named a vault NMI no longer has")
			evidence, _ := json.Marshal(map[string]any{"vault_id": args.Vault, "psp_id": args.PSPID, "notice": args.Notice})
			for i := range missing {
				missing[i].Body = evidence
			}
			action := fmt.Sprintf("NMI's account updater named vault %s, which NMI answers missing under this PSP's current key; check the PSP credentials, then ask the customer to add a new card", args.Vault)
			_, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: args.MerchantID, Type: incidents.CardMissing, PSP: &args.PSPID, Subject: UpdaterVaultMissing, Action: action, Evidence: evidence}, missing...)
			return err
		}
		return nil
	})
}

func checkUpdaterSnapshot(before, current gen.BillingPaymentMethod) (bool, error) {
	if current.ErasureOperationID != nil || current.ErasedAt != nil ||
		derefUUID(before.PspID) != derefUUID(current.PspID) ||
		models.DerefStr(before.RailCustomerRef) != models.DerefStr(current.RailCustomerRef) ||
		models.DerefStr(before.RailMethodRef) != models.DerefStr(current.RailMethodRef) {
		return false, nil
	}
	if before.Version != current.Version {
		return false, fmt.Errorf("nmi card update: card %s changed during the vault read", before.ID)
	}
	return true, nil
}
