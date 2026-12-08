package recurring

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	safecast "github.com/ccoveille/go-safecast/v2"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/integrations/solana/subscriptions"
)

// maxPlanPoolSlots caps per-terms slot probing so a runaway wallet cannot
// force unbounded chain reads or plan publications.
const maxPlanPoolSlots uint32 = 1024

// LazyPlanID deterministically derives the uint64 on-chain plan_id for a
// merchant PSP's billing terms and pool slot.
func LazyPlanID(merchantID, pspID uuid.UUID, mint string, amountBaseUnits, periodHours uint64, treasury solanago.PublicKey, slot uint32) uint64 {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "openrails:solana-plan:v1:%s:%s:%s:%d:%d:%s:%d",
		merchantID.String(), pspID.String(), strings.TrimSpace(mint), amountBaseUnits, periodHours, treasury.String(), slot)
	sum := h.Sum(nil)
	return binary.BigEndian.Uint64(sum[:8])
}

// PlanRecord is a cached on-chain Plan PDA stored in billing.solana_plans.
type PlanRecord struct {
	MerchantID      billing.MerchantID
	PSPID           uuid.UUID
	Mint            string
	MintSymbol      string
	AmountBaseUnits uint64
	PeriodHours     uint64
	Treasury        string
	Slot            uint32
	PlanPDA         string
	PlanID          uint64
	PlanOwner       string
	PlanCreatedAt   int64
}

// PlanStore persists cached lazy Solana Plan PDAs and looks up a subscriber
// wallet's existing subscription PDAs to avoid (plan_pda, subscriber) PDA
// collisions on the official delegation program.
type PlanStore interface {
	ListPlansByTerms(ctx context.Context, merchantID billing.MerchantID, pspID uuid.UUID, mint string, amountBaseUnits, periodHours uint64, treasury string) ([]PlanRecord, error)
	UpsertPlan(ctx context.Context, rec PlanRecord, now time.Time) (PlanRecord, error)
	ListWalletSubscriptionPDAs(ctx context.Context, merchantID billing.MerchantID, pspID uuid.UUID, wallet string) ([]string, error)
}

// DBPlanStore backs PlanStore with PostgreSQL billing.solana_plans.
type DBPlanStore struct {
	db *db.DB
}

// NewDBPlanStore builds a PostgreSQL-backed PlanStore.
func NewDBPlanStore(d *db.DB) *DBPlanStore {
	return &DBPlanStore{db: d}
}

func (s *DBPlanStore) ListPlansByTerms(ctx context.Context, merchantID billing.MerchantID, pspID uuid.UUID, mint string, amountBaseUnits, periodHours uint64, treasury string) ([]PlanRecord, error) {
	amt, err := safecast.Convert[int64](amountBaseUnits)
	if err != nil {
		return nil, fmt.Errorf("recurring: amount_base_units overflow: %w", err)
	}
	period, err := safecast.Convert[int32](periodHours)
	if err != nil {
		return nil, fmt.Errorf("recurring: period_hours overflow: %w", err)
	}
	rows, err := s.db.Gen(ctx).ListSolanaPlansByTerms(ctx, gen.ListSolanaPlansByTermsParams{
		MerchantID:      merchantID.UUID(),
		PspID:           pspID,
		Mint:            mint,
		AmountBaseUnits: amt,
		PeriodHours:     period,
		Treasury:        treasury,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PlanRecord, 0, len(rows))
	for _, r := range rows {
		rec, err := planRecordFromGen(r)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *DBPlanStore) UpsertPlan(ctx context.Context, rec PlanRecord, now time.Time) (PlanRecord, error) {
	amt, err := safecast.Convert[int64](rec.AmountBaseUnits)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: amount_base_units overflow: %w", err)
	}
	period, err := safecast.Convert[int32](rec.PeriodHours)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: period_hours overflow: %w", err)
	}
	slot, err := safecast.Convert[int32](rec.Slot)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: slot overflow: %w", err)
	}
	row, err := s.db.Gen(ctx).UpsertSolanaPlan(ctx, gen.UpsertSolanaPlanParams{
		MerchantID:      rec.MerchantID.UUID(),
		PspID:           rec.PSPID,
		Mint:            rec.Mint,
		MintSymbol:      rec.MintSymbol,
		AmountBaseUnits: amt,
		PeriodHours:     period,
		Treasury:        rec.Treasury,
		Slot:            slot,
		PlanPda:         rec.PlanPDA,
		PlanID:          strconv.FormatUint(rec.PlanID, 10),
		PlanOwner:       rec.PlanOwner,
		PlanCreatedAt:   rec.PlanCreatedAt,
		Now:             now.UTC(),
	})
	if err != nil {
		return PlanRecord{}, err
	}
	return planRecordFromGen(gen.ListSolanaPlansByTermsRow(row))
}

func (s *DBPlanStore) ListWalletSubscriptionPDAs(ctx context.Context, merchantID billing.MerchantID, pspID uuid.UUID, wallet string) ([]string, error) {
	return s.db.Gen(ctx).ListSolanaSubscriptionPDAsByWallet(ctx, gen.ListSolanaSubscriptionPDAsByWalletParams{
		MerchantID:       merchantID.UUID(),
		PspID:            pspID,
		SubscriberWallet: wallet,
	})
}

func planRecordFromGen(r gen.ListSolanaPlansByTermsRow) (PlanRecord, error) {
	planID, err := strconv.ParseUint(strings.TrimSpace(r.PlanID), 10, 64)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: decode solana_plans.plan_id %q: %w", r.PlanID, err)
	}
	amt, err := safecast.Convert[uint64](r.AmountBaseUnits)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: decode solana_plans.amount_base_units: %w", err)
	}
	period, err := safecast.Convert[uint64](r.PeriodHours)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: decode solana_plans.period_hours: %w", err)
	}
	slot, err := safecast.Convert[uint32](r.Slot)
	if err != nil {
		return PlanRecord{}, fmt.Errorf("recurring: decode solana_plans.slot: %w", err)
	}
	return PlanRecord{
		MerchantID:      billing.MerchantID(r.MerchantID),
		PSPID:           r.PspID,
		Mint:            r.Mint,
		MintSymbol:      r.MintSymbol,
		AmountBaseUnits: amt,
		PeriodHours:     period,
		Treasury:        r.Treasury,
		Slot:            slot,
		PlanPDA:         r.PlanPda,
		PlanID:          planID,
		PlanOwner:       r.PlanOwner,
		PlanCreatedAt:   r.PlanCreatedAt,
	}, nil
}

// ResolvePlanInput names the exact recurring billing terms and subscriber
// wallet to resolve or lazily mint an on-chain Plan PDA for.
type ResolvePlanInput struct {
	MerchantID       billing.MerchantID
	PSPID            uuid.UUID
	SubscriberWallet string
	TokenSymbol      string
	AmountBaseUnits  uint64
	AmountDecimals   int
	PeriodHours      uint64
	Treasury         string
}

// ResolvePlan returns a reusable on-chain Plan PDA for (merchant, psp, mint,
// amount_base_units, period_hours, treasury) whose Subscription PDA for
// SubscriberWallet is unoccupied, lazily minting and caching a new slot only
// when no free reusable Plan PDA exists.
func (s *PlanService) ResolvePlan(ctx context.Context, store PlanStore, in ResolvePlanInput) (*PlanHandle, error) {
	if s == nil {
		return nil, ErrNoCranker
	}
	if store == nil {
		return nil, errors.New("recurring: plan store is required")
	}
	if in.PSPID == uuid.Nil {
		return nil, errors.New("recurring: psp_id is required")
	}
	if in.AmountBaseUnits == 0 {
		return nil, errors.New("recurring: plan amount must be > 0")
	}
	if in.PeriodHours == 0 || in.PeriodHours > maxPeriodHours {
		return nil, fmt.Errorf("recurring: period_hours must be in (0, %d]", maxPeriodHours)
	}
	subscriber, err := solanago.PublicKeyFromBase58(strings.TrimSpace(in.SubscriberWallet))
	if err != nil {
		return nil, fmt.Errorf("recurring: invalid subscriber wallet: %w", err)
	}
	symbol := normalizeSymbol(in.TokenSymbol)
	mintStr, err := ResolveRecurringMintFromTokens(symbol, s.tokens.of(ctx))
	if err != nil {
		return nil, err
	}
	mint, err := solanago.PublicKeyFromBase58(mintStr)
	if err != nil {
		return nil, fmt.Errorf("recurring: invalid configured mint %q: %w", mintStr, err)
	}
	decimals, err := s.mintDecimals(ctx, mintStr)
	if err != nil {
		return nil, err
	}
	if in.AmountDecimals > 0 && in.AmountDecimals != decimals {
		return nil, fmt.Errorf("recurring: plan amount %d was computed at %d decimals but mint %s (%s) has %d on-chain",
			in.AmountBaseUnits, in.AmountDecimals, symbol, mintStr, decimals)
	}
	var treasury solanago.PublicKey
	if strings.TrimSpace(in.Treasury) != "" {
		treasury, err = solanago.PublicKeyFromBase58(strings.TrimSpace(in.Treasury))
		if err != nil {
			return nil, fmt.Errorf("recurring: invalid treasury %q: %w", in.Treasury, err)
		}
	} else {
		treasury, err = s.Treasury(ctx, in.MerchantID)
		if err != nil {
			return nil, err
		}
	}

	cached, err := store.ListPlansByTerms(ctx, in.MerchantID, in.PSPID, mintStr, in.AmountBaseUnits, in.PeriodHours, treasury.String())
	if err != nil {
		return nil, fmt.Errorf("recurring: list cached solana plans: %w", err)
	}
	bySlot := make(map[uint32]PlanRecord, len(cached))
	for _, rec := range cached {
		bySlot[rec.Slot] = rec
	}

	existingSubs, err := store.ListWalletSubscriptionPDAs(ctx, in.MerchantID, in.PSPID, subscriber.String())
	if err != nil {
		return nil, fmt.Errorf("recurring: list wallet subscriptions: %w", err)
	}
	takenSubPDAs := make(map[string]struct{}, len(existingSubs))
	for _, pda := range existingSubs {
		takenSubPDAs[pda] = struct{}{}
	}

	subOccupied := func(planPDA solanago.PublicKey) (bool, error) {
		subPDA, _, derr := subscriptions.DeriveSubscriptionPDA(planPDA, subscriber)
		if derr != nil {
			return false, fmt.Errorf("recurring: derive subscription pda: %w", derr)
		}
		if _, exists := takenSubPDAs[subPDA.String()]; exists {
			return true, nil
		}
		if s.reader != nil {
			data, rerr := s.reader.GetAccountData(ctx, subPDA)
			if rerr != nil {
				return false, fmt.Errorf("recurring: read subscription pda %s: %w", subPDA, rerr)
			}
			if len(data) > 0 {
				return true, nil
			}
		}
		return false, nil
	}

	for slot := uint32(0); slot < maxPlanPoolSlots; slot++ {
		if rec, ok := bySlot[slot]; ok {
			planPDA, perr := solanago.PublicKeyFromBase58(rec.PlanPDA)
			if perr != nil {
				continue
			}
			owner, oerr := solanago.PublicKeyFromBase58(rec.PlanOwner)
			if oerr != nil {
				continue
			}
			createdAt := rec.PlanCreatedAt
			if s.reader != nil {
				acct, rerr := s.ReadPlanAccount(ctx, planPDA)
				if errors.Is(rerr, ErrPlanMissingOnChain) || errors.Is(rerr, ErrPlanAccountInvalid) {
					continue
				}
				if rerr != nil {
					return nil, fmt.Errorf("recurring: read cached plan %s: %w", planPDA, rerr)
				}
				if !acct.Active || !acct.Mint.Equals(mint) || acct.Amount != in.AmountBaseUnits || acct.PeriodHours != in.PeriodHours {
					continue
				}
				if planPaysInto(planPDA, acct.Destinations, treasury) != nil {
					continue
				}
				if perr := s.CanPull(ctx, acct.Owner, acct.Pullers); perr != nil {
					if errors.Is(perr, ErrUnheldPlan) {
						continue
					}
					return nil, perr
				}
				createdAt = acct.CreatedAt
			} else if perr := s.CanPull(ctx, owner, [4]solanago.PublicKey{}); perr != nil {
				if errors.Is(perr, ErrUnheldPlan) {
					continue
				}
				return nil, perr
			}
			occupied, cerr := subOccupied(planPDA)
			if cerr != nil {
				return nil, cerr
			}
			if occupied {
				continue
			}
			return &PlanHandle{
				PlanPDA:         rec.PlanPDA,
				PlanID:          rec.PlanID,
				Mint:            rec.Mint,
				MintSymbol:      rec.MintSymbol,
				AmountBaseUnits: rec.AmountBaseUnits,
				PeriodHours:     rec.PeriodHours,
				CreatedAt:       createdAt,
				MerchantAddress: rec.PlanOwner,
				Treasury:        rec.Treasury,
			}, nil
		}

		// Slot not yet cached: derive deterministic Plan PDA for this slot and
		// lazily publish it unless the subscriber already occupies it on-chain.
		owner, perr := s.Publisher(ctx)
		if perr != nil {
			return nil, fmt.Errorf("recurring: resolve plan publisher: %w", perr)
		}
		planID := LazyPlanID(in.MerchantID.UUID(), in.PSPID, mintStr, in.AmountBaseUnits, in.PeriodHours, treasury, slot)
		planPDA, _, derr := subscriptions.DerivePlanPDA(owner, planID)
		if derr != nil {
			return nil, fmt.Errorf("recurring: derive plan pda: %w", derr)
		}
		occupied, cerr := subOccupied(planPDA)
		if cerr != nil {
			return nil, cerr
		}
		if occupied {
			continue
		}
		handle, perr := s.PublishPlan(ctx, PublishPlanInput{
			MerchantID:      in.MerchantID,
			PlanID:          planID,
			TokenSymbol:     symbol,
			AmountBaseUnits: in.AmountBaseUnits,
			AmountDecimals:  decimals,
			PeriodHours:     in.PeriodHours,
			EndTs:           0,
		})
		if perr != nil {
			return nil, perr
		}
		saved, uerr := store.UpsertPlan(ctx, PlanRecord{
			MerchantID:      in.MerchantID,
			PSPID:           in.PSPID,
			Mint:            handle.Mint,
			MintSymbol:      handle.MintSymbol,
			AmountBaseUnits: handle.AmountBaseUnits,
			PeriodHours:     handle.PeriodHours,
			Treasury:        handle.Treasury,
			Slot:            slot,
			PlanPDA:         handle.PlanPDA,
			PlanID:          handle.PlanID,
			PlanOwner:       handle.MerchantAddress,
			PlanCreatedAt:   handle.CreatedAt,
		}, s.now())
		if uerr != nil {
			return nil, fmt.Errorf("recurring: cache solana plan %s: %w", handle.PlanPDA, uerr)
		}
		return &PlanHandle{
			PlanPDA:         saved.PlanPDA,
			PlanID:          saved.PlanID,
			Mint:            saved.Mint,
			MintSymbol:      saved.MintSymbol,
			AmountBaseUnits: saved.AmountBaseUnits,
			PeriodHours:     saved.PeriodHours,
			CreatedAt:       saved.PlanCreatedAt,
			MerchantAddress: saved.PlanOwner,
			Treasury:        saved.Treasury,
			Signature:       handle.Signature,
		}, nil
	}

	return nil, fmt.Errorf("recurring: exhausted %d Solana plan slots for subscriber %s", maxPlanPoolSlots, subscriber)
}
