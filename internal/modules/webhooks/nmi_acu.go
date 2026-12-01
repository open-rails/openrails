package webhooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/paymentmethods"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/railresolve"
)

// acuAdvice maps NMI's Account Updater notices that carry no card.
var acuAdvice = map[string]paymentmethods.CardAdvice{
	EventTypeNMIACUClosedAccount:   paymentmethods.AdviceClosed,
	EventTypeNMIACUContactCustomer: paymentmethods.AdviceContactCardholder,
}

// KindNMICardUpdate is NMICardUpdateArgs' River kind.
const KindNMICardUpdate = "openrails.nmi_card_update"

// NMICardUpdateArgs is one vault an Account Updater summary named, read for
// the details NMI now holds of the cards OpenRails stores on it.
type NMICardUpdateArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	PSPID      uuid.UUID `json:"psp_id"`
	Vault      string    `json:"vault"`
	// Notice is the summary's event id: a card takes one version from it.
	Notice string `json:"notice"`
}

func (NMICardUpdateArgs) Kind() string { return KindNMICardUpdate }

// InsertOpts collapses a redelivered summary's reads of one vault.
func (NMICardUpdateArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 10, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}}
}

// handleACUEvent applies an NMI Account Updater summary to the stored cards
// it names, a vault's billing entry or the card a named schedule charges,
// through ApplyCardLifecycle:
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
		return MarkWebhookErrorNonRetryable(err)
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
	cards, err := s.acuCards(ctx, mid.UUID(), psp, entries)
	if err != nil {
		return err
	}
	logger := s.Log.With("event_type", s.Data.EventType, "entries", len(entries), "methods", len(cards))
	if len(cards) == 0 {
		logger.InfoContext(ctx, "NMI account updater notice names no stored card here")
		return nil
	}
	advice, isAdvice := acuAdvice[s.Data.EventType]
	now := s.now()
	err = s.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := s.DB.NewWithPgxTx(tx)
		queued := map[string]bool{}
		for _, m := range cards {
			if isAdvice {
				ev := paymentmethods.CardEvent{MerchantID: mid.UUID(), PaymentMethodID: m.ID, Source: paymentmethods.SourceNMIACU, EventRef: s.Data.EventID, Advice: advice, At: now}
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
			args := NMICardUpdateArgs{MerchantID: mid.UUID(), PSPID: psp, Vault: vault, Notice: s.Data.EventID}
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
func (s *NMIWebhookService) acuCards(ctx context.Context, merchantID, psp uuid.UUID, entries []NMIACUEntry) ([]gen.BillingPaymentMethod, error) {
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
			if ok {
				add(m)
			}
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

// NMICardUpdater reads one vault an Account Updater summary named and gives
// each card OpenRails stores on it the details NMI now holds, through
// ApplyCardLifecycle: a reissued card wakes the renewals waiting on it.
type NMICardUpdater struct {
	DB        *db.DB
	Clock     clockwork.Clock
	NMI       railresolve.NMIClientResolver
	Lifecycle *subscriptions.SubscriptionLifecycleService
	Log       *slog.Logger
}

// Apply reads args' vault and applies it; ctx is the merchant's.
func (u *NMICardUpdater) Apply(ctx context.Context, args NMICardUpdateArgs) error {
	if u.NMI == nil || u.Lifecycle == nil || u.Clock == nil {
		return errors.New("nmi card update: not wired")
	}
	ctx = db.WithPSPID(ctx, args.PSPID)
	methods, err := u.DB.Gen(ctx).ListVaultPaymentMethods(ctx, gen.ListVaultPaymentMethodsParams{MerchantID: args.MerchantID, PspID: args.PSPID, RailCustomerRef: args.Vault})
	if err != nil || len(methods) == 0 {
		return err
	}
	client, ok, err := u.NMI.ResolveNMIClient(ctx, args.MerchantID, &args.PSPID)
	if err != nil || !ok || client == nil {
		return fmt.Errorf("nmi card update: client for %s unavailable: %v", args.PSPID, err)
	}
	customer, found, err := client.GetCustomer(ctx, args.Vault)
	if err != nil {
		return fmt.Errorf("nmi card update: read vault: %w", err)
	}
	logger := u.Log.With("vault_id", args.Vault, "notice", args.Notice)
	if !found {
		logger.WarnContext(ctx, "NMI account updater named a vault NMI no longer has")
		return nil
	}
	now := u.Clock.Now()
	return u.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		d := u.DB.NewWithPgxTx(tx)
		for _, m := range methods {
			card, err := intents.NMIVaultCard(customer, models.DerefStr(m.RailMethodRef))
			if err != nil {
				logger.WarnContext(ctx, "NMI account updater: the vault no longer holds this card as stored", logx.Err(err), "payment_method_id", m.ID)
				continue
			}
			ev := paymentmethods.CardEvent{MerchantID: args.MerchantID, PaymentMethodID: m.ID, Source: paymentmethods.SourceNMIACU, EventRef: args.Notice, Card: paymentmethods.Card{Card: card}, At: now}
			if _, _, err := u.Lifecycle.ApplyCardLifecycle(ctx, d, ev); err != nil {
				return err
			}
		}
		return nil
	})
}
