package merchantarchive

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func validateInitialEnrollmentReferences(ctx context.Context, tx pgx.Tx, mid billing.MerchantID) error {
	q := gen.New(tx)
	var after *uuid.UUID
	for {
		rows, err := q.ListRetainedInitialEnrollmentsForArchive(ctx, gen.ListRetainedInitialEnrollmentsForArchiveParams{MerchantID: mid.UUID(), AfterID: after, PageSize: 256})
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for _, op := range rows {
			if err := validateInitialEnrollmentReference(ctx, q, op); err != nil {
				return &Error{Code: "unsupported_state", Table: "actions", Count: 1, Err: err}
			}
		}
		id := rows[len(rows)-1].ID
		after = &id
	}
}

func validateInitialEnrollmentReference(ctx context.Context, q *gen.Queries, op gen.BillingAction) error {
	if err := intents.ValidateInitialMembershipTerminal(op); err != nil {
		return err
	}
	p, err := subscriptions.DecodeInitialMembershipPayload(op)
	if err != nil {
		return err
	}
	var evidence struct {
		SubscriptionID         uuid.UUID `json:"subscription_id"`
		TransactionID          string    `json:"transaction_id"`
		ProviderSubscriptionID string    `json:"provider_subscription_id"`
	}
	if err := json.Unmarshal(op.ResultEvidence, &evidence); err != nil {
		return err
	}
	// A succeeded operation's history is on the membership its completion
	// recorded: a Successor upgrade's successor when it completed before
	// upgrades kept their membership.
	terms := p.Terms
	if op.Status == intents.StatusSucceeded {
		terms.SubscriptionID = evidence.SubscriptionID
	}
	row, subErr := q.GetInitialMembershipForArchive(ctx, gen.GetInitialMembershipForArchiveParams{MerchantID: op.MerchantID, ID: terms.SubscriptionID})
	if !p.Change() && (op.Status == intents.StatusFailedTerminal || subErr == nil && row.Status == "pending") {
		hasGrant, err := q.HasInitialMembershipAccess(ctx, gen.HasInitialMembershipAccessParams{MerchantID: op.MerchantID, SubscriptionID: terms.SubscriptionID})
		if err != nil {
			return err
		}
		if hasGrant {
			return errors.New("refused or pending initial membership has access grants")
		}
	}
	if op.Status == intents.StatusFailedTerminal {
		if !p.Change() {
			if subErr == nil {
				return errors.New("refused initial enrollment has a membership")
			}
			if !errors.Is(subErr, pgx.ErrNoRows) {
				return subErr
			}
		}
		if p.Terms.PaymentID == uuid.Nil {
			return nil
		}
		// A refused or unsent enrollment moved no money: a decline is a
		// payment attempt, never a payment.
		_, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: op.MerchantID, ID: p.Terms.PaymentID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return errors.New("refused initial enrollment has a payment")
	}
	if subErr != nil {
		return subErr
	}
	sub, err := models.SubscriptionFromGen(row)
	if err != nil {
		return err
	}
	if err := terms.ValidateSubscriptionIdentity(sub, models.Rail(op.Rail), evidence.ProviderSubscriptionID); err != nil {
		return err
	}
	price, err := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: op.MerchantID, ID: p.Terms.PriceID})
	if err != nil {
		return err
	}
	if price.ProductID != p.Terms.ProductID {
		return errors.New("initial accepted price belongs to another product")
	}
	receipt, paid, err := intents.LoadCollectedReceipt(op)
	if err != nil {
		return err
	}
	if p.Change() && paid && receipt.ReversalKind() != "" {
		return nil
	}
	if p.Terms.Amount > 0 {
		row, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: op.MerchantID, ID: p.Terms.PaymentID})
		if err != nil {
			return err
		}
		payment, err := models.PaymentFromGen(row)
		if err != nil {
			return err
		}
		if err := subscriptions.ValidateInitialMembershipPayment(terms, payment, models.Rail(op.Rail), evidence.TransactionID); err != nil {
			return err
		}
	}
	historyTerms := terms
	if paid && receipt.ReversalKind() != "" {
		if sub.Status != models.StatusCanceled {
			return errors.New("reversed initial payment has an active agreement")
		}
		hasGrant, err := q.HasInitialMembershipAccess(ctx, gen.HasInitialMembershipAccessParams{MerchantID: op.MerchantID, SubscriptionID: sub.ID})
		if err != nil {
			return err
		}
		if hasGrant {
			return errors.New("reversed initial payment granted access")
		}
		return nil
	}
	if p.Terms.Adds != nil || p.Terms.ItemChange != nil {
		return nil
	}
	if p.Upgrade() {
		history, err := q.ListRenewalAccessForArchive(ctx, gen.ListRenewalAccessForArchiveParams{MerchantID: op.MerchantID, SubscriptionID: terms.SubscriptionID, PeriodStart: historyTerms.PeriodStart, RowLimit: subscriptions.InitialMembershipGrantLimit})
		if err != nil {
			return err
		}
		return subscriptions.ValidateUpgradeAccessHistory(op.MerchantID, historyTerms, history)
	}
	history, err := q.ListInitialMembershipAccess(ctx, gen.ListInitialMembershipAccessParams{MerchantID: op.MerchantID, SubscriptionID: terms.SubscriptionID, Before: historyTerms.PeriodEnd, RowLimit: subscriptions.InitialMembershipGrantLimit})
	if err != nil {
		return err
	}
	return subscriptions.ValidateInitialMembershipHistory(op.MerchantID, historyTerms, history)
}
