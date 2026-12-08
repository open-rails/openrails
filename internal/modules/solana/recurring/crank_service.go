package recurring

import (
	"context"
	"fmt"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	solanaint "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
)

// CrankService executes the recurring pull: one transfer_subscription per
// subscriber per cycle. An authorized puller (a hot cranker whitelisted in
// Plan.Pullers[4], or Plan.Owner for legacy plans) signs and pays gas; funds
// move from the subscriber's token account to the treasury the plan pays.
type CrankService struct {
	submitter Submitter
	reader    solanaint.ChainReader
}

// presubmitSubmitter persists the signed signature and its chain terminal via
// the caller's hook before submission, so a crash mid-submit is resolvable by
// a chain read.
type presubmitSubmitter interface {
	SubmitWithPresubmit(ctx context.Context, tenantID billing.MerchantID, signerPub solanago.PublicKey, instructions []solanago.Instruction, presubmit func(solanago.Signature, solanaint.ChainTerminal) error) (solanago.Signature, error)
}

// NewCrankService builds a CrankService over the cranker's Submitter and
// optional chain reader (used to read Plan.Pullers[4] when selecting the
// puller signer).
func NewCrankService(submitter Submitter, reader solanaint.ChainReader) *CrankService {
	return &CrankService{submitter: submitter, reader: reader}
}

// CanPull refuses a plan for which no listed cranker holds either a whitelisted
// Pullers[4] key or the plan owner's key (ErrUnheldPlan): its pulls cannot be
// signed.
func (s *CrankService) CanPull(ctx context.Context, planPDA, owner string) error {
	pdaKey, err := parseKey("plan_pda", planPDA)
	if err != nil {
		return err
	}
	ownerKey, err := parseKey("plan owner", owner)
	if err != nil {
		return err
	}
	_, _, err = s.resolvePuller(ctx, pdaKey, ownerKey)
	return err
}

func (s *CrankService) resolvePuller(ctx context.Context, planPDA, owner solanago.PublicKey) (solanaint.Signer, solanago.PublicKey, error) {
	pullers, err := readPlanPullers(ctx, s.reader, planPDA, owner)
	if err != nil {
		return nil, solanago.PublicKey{}, err
	}
	return s.submitter.Puller(ctx, owner, pullers)
}

// readPlanPullers reads on-chain Pullers[4] for planPDA when reader is armed
// and the on-chain plan's owner matches expectedOwner. Missing accounts return
// an empty puller set (legacy owner-only fallback); RPC errors propagate so
// callers retry operationally.
func readPlanPullers(ctx context.Context, reader solanaint.ChainReader, planPDA, expectedOwner solanago.PublicKey) ([4]solanago.PublicKey, error) {
	var empty [4]solanago.PublicKey
	if reader == nil || planPDA.IsZero() {
		return empty, nil
	}
	data, err := reader.GetAccountData(ctx, planPDA)
	if err != nil {
		return empty, fmt.Errorf("recurring: read plan %s: %w", planPDA, err)
	}
	if len(data) == 0 {
		return empty, nil
	}
	acct, err := subscriptions.DecodePlanAccount(data)
	if err != nil || !acct.Owner.Equals(expectedOwner) {
		return empty, nil
	}
	return acct.Pullers, nil
}

// CrankWithPresubmit pulls amountBaseUnits for one subscription with a
// signature write-ahead: presubmit(sig, terminal) runs after signing, before
// submission; terminal is when the signed transaction stops being landable.
// An underfunded pull reverts atomically (no partial charge); the caller
// classifies the error. A non-Nil memoLocalID (the durable pull-intent id)
// stamps an SPL Memo before the transfer: a discovery hint, never money truth.
func (s *CrankService) CrankWithPresubmit(ctx context.Context, tenantID billing.MerchantID, sub *models.SolanaSubscription, amountBaseUnits uint64, memoLocalID uuid.UUID, presubmit func(signature string, terminal solanaint.ChainTerminal) error) (string, error) {
	if sub == nil {
		return "", fmt.Errorf("recurring: nil subscription")
	}
	ps, ok := s.submitter.(presubmitSubmitter)
	if !ok || presubmit == nil {
		return "", fmt.Errorf("recurring: a pull requires its signature write-ahead")
	}
	if amountBaseUnits == 0 {
		return "", fmt.Errorf("recurring: crank amount must be > 0")
	}

	owner, err := parseKey("merchant_address", sub.MerchantAddress)
	if err != nil {
		return "", err
	}
	treasury, err := parseKey("treasury", sub.Treasury)
	if err != nil {
		return "", err
	}
	mint, err := parseKey("mint", sub.Mint)
	if err != nil {
		return "", err
	}
	subscriber, err := parseKey("subscriber_wallet", sub.SubscriberWallet)
	if err != nil {
		return "", err
	}
	planPDA, err := parseKey("plan_pda", sub.PlanPDA)
	if err != nil {
		return "", err
	}
	_, caller, err := s.resolvePuller(ctx, planPDA, owner)
	if err != nil {
		return "", err
	}
	subPDA, err := parseKey("subscription_pda", sub.SubscriptionPDA)
	if err != nil {
		return "", err
	}
	saPDA, err := parseKey("authority_pda", sub.AuthorityPDA)
	if err != nil {
		return "", err
	}

	delegatorATA, _, err := subscriptions.DeriveATA(subscriber, mint, solanago.TokenProgramID)
	if err != nil {
		return "", fmt.Errorf("recurring: derive delegator ata: %w", err)
	}
	receiverATA, _, err := subscriptions.DeriveATA(treasury, mint, solanago.TokenProgramID)
	if err != nil {
		return "", fmt.Errorf("recurring: derive receiver ata: %w", err)
	}
	eventAuth, _, err := subscriptions.DeriveEventAuthority()
	if err != nil {
		return "", fmt.Errorf("recurring: derive event authority: %w", err)
	}

	ix := subscriptions.BuildTransferSubscription(subscriptions.TransferSubscriptionParams{
		SubscriptionPDA:       subPDA,
		PlanPDA:               planPDA,
		SubscriptionAuthority: saPDA,
		DelegatorATA:          delegatorATA,
		ReceiverATA:           receiverATA,
		Caller:                caller,
		Mint:                  mint,
		TokenProgram:          solanago.TokenProgramID,
		EventAuthority:        eventAuth,
		Amount:                amountBaseUnits,
		Delegator:             subscriber,
	})

	instructions := []solanago.Instruction{ix}
	if memoLocalID != uuid.Nil {
		// Memo before the transfer, as in Solana Pay.
		memoIx := solanaint.NewMemoInstruction(solanaint.PurchaseMemo(memoLocalID))
		instructions = []solanago.Instruction{memoIx, ix}
	}
	sig, err := ps.SubmitWithPresubmit(ctx, tenantID, caller, instructions, func(sig solanago.Signature, terminal solanaint.ChainTerminal) error {
		return presubmit(sig.String(), terminal)
	})
	if err != nil {
		return "", err
	}
	return sig.String(), nil
}

func parseKey(field, value string) (solanago.PublicKey, error) {
	k, err := solanago.PublicKeyFromBase58(value)
	if err != nil {
		return solanago.PublicKey{}, fmt.Errorf("recurring: invalid %s %q: %w", field, value, err)
	}
	return k, nil
}
