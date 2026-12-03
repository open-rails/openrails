package blocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/findings"
	"github.com/open-rails/openrails/internal/intents/wake"
	"github.com/open-rails/openrails/internal/notice"
	"github.com/open-rails/openrails/internal/pspreads"
)

// Release is the fix of cause, in the transaction q runs in: every
// operation blocked on it is due now and woken, in the order it was
// created, every read blocked on it is due now and its PSP's reads job
// woken, and the cause's finding closes once the cause no longer holds. A
// cause held everywhere (the deployment's breaker) releases every merchant's
// work. It reports how many operations it released. A change of the
// merchant's controls also runs its due work (QueueDue).
func Release(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, now time.Time) (int, error) {
	return release(ctx, q, merchantID, cause, now, cause.Everywhere())
}

// ReleaseOrphans is the fix of an orphan cause (a price mapped, a customer
// linked), in the transaction q runs in: when its finding holds orphans to
// place they are placed again (openrails.orphans_place), and the finding
// closes with the last one placed. It takes no lock: a fix and a keep racing past each other
// are caught by the recheck of the open orphan causes. A price mapped also
// returns the import records blocked on it to their import's review.
func ReleaseOrphans(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause) error {
	if !cause.Orphans() {
		return fmt.Errorf("release %s: no orphan cause", cause)
	}
	psp, _ := cause.PSP()
	if cause.Kind() == KindPriceUnmapped {
		if _, err := q.UnblockImportRecordsOfPlan(ctx, gen.UnblockImportRecordsOfPlanParams{MerchantID: merchantID, PspID: psp, Plan: cause.ref(),
			Reason: UnmappedPlanReason(cause.ref())}); err != nil {
			return fmt.Errorf("release %s: import records: %w", cause, err)
		}
	}
	placeable, err := q.CausePlaceable(ctx, gen.CausePlaceableParams{MerchantID: merchantID, FindingType: cause.FindingType(), PspID: psp, CauseKey: string(cause)})
	if err != nil || !placeable {
		return err
	}
	return queuePlace(ctx, q, merchantID, cause, 0)
}

// UnmappedPlanReason is why an import could not land a subscription whose
// plan no price maps; mapping the plan clears exactly this.
func UnmappedPlanReason(plan string) string {
	return fmt.Sprintf("plan %q is unmapped: map it, then link and apply again", plan)
}

// ReleaseEverywhere is Release for every merchant whose work waits on cause
// (a change that lifts it for all of them: the book armed).
func ReleaseEverywhere(ctx context.Context, q *gen.Queries, cause Cause, now time.Time) (int, error) {
	return release(ctx, q, uuid.Nil, cause, now, true)
}

// releaseBatchLimit caps each batched release update and bulk wake insert.
const releaseBatchLimit = 500

func release(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, now time.Time, everywhere bool) (int, error) {
	if cause.Orphans() {
		return 0, ReleaseOrphans(ctx, q, merchantID, cause)
	}
	seenMerchants := map[uuid.UUID]struct{}{}
	merchants := []uuid.UUID{}
	addMerchant := func(id uuid.UUID) {
		if _, ok := seenMerchants[id]; ok {
			return
		}
		seenMerchants[id] = struct{}{}
		merchants = append(merchants, id)
	}
	if merchantID != uuid.Nil {
		addMerchant(merchantID)
	}
	totalReleased := 0
	opts := wake.Opts(now)
	for {
		rows, err := q.ReleaseBlockedOperations(ctx, gen.ReleaseBlockedOperationsParams{
			Now: now.UTC(), Everywhere: everywhere, MerchantID: merchantID, Cause: string(cause), RowLimit: releaseBatchLimit,
		})
		if err != nil {
			return 0, fmt.Errorf("release %s: %w", cause, err)
		}
		if len(rows) == 0 {
			break
		}
		// uuidv7: id order is creation order.
		slices.SortFunc(rows, func(a, b gen.ReleaseBlockedOperationsRow) int {
			if c := strings.Compare(a.MerchantID.String(), b.MerchantID.String()); c != 0 {
				return c
			}
			return strings.Compare(a.ID.String(), b.ID.String())
		})
		jobs := make([]river.InsertManyParams, 0, len(rows))
		for _, row := range rows {
			jobs = append(jobs, river.InsertManyParams{
				Args:       wake.Args{MerchantID: row.MerchantID, IntentID: row.ID, Released: true},
				InsertOpts: opts,
			})
			addMerchant(row.MerchantID)
		}
		// Without a producer the overdue scan queues their wakes.
		if _, err := db.InsertManyRiverJobsWith(ctx, q, jobs); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return 0, fmt.Errorf("release %s: wake batch: %w", cause, err)
		}
		totalReleased += len(rows)
		if len(rows) < releaseBatchLimit {
			break
		}
	}
	reads, err := q.ReleaseBlockedReads(ctx, gen.ReleaseBlockedReadsParams{Now: now.UTC(), Everywhere: everywhere, MerchantID: merchantID, Cause: string(cause)})
	if err != nil {
		return 0, fmt.Errorf("release %s: reads: %w", cause, err)
	}
	for _, r := range reads {
		if err := pspreads.Wake(ctx, q, r.MerchantID, r.PspID); err != nil && !errors.Is(err, db.ErrNoRiverProducer) {
			return 0, fmt.Errorf("release %s: wake the reads of %s: %w", cause, r.PspID, err)
		}
		addMerchant(r.MerchantID)
	}
	if cause == MerchantReadonly {
		if err := wakeNotices(ctx, q, merchantID, everywhere); err != nil {
			return 0, fmt.Errorf("release %s: %w", cause, err)
		}
	}
	for _, mid := range merchants {
		if err := settle(ctx, q, mid, cause, now); err != nil {
			return 0, fmt.Errorf("release %s: %w", cause, err)
		}
	}
	return totalReleased, nil
}

// wakeNotices makes the customer and event notices held for readonly writes
// (snoozed notice jobs) run now, the merchant's or, everywhere, every
// merchant's. One running may have read the writes before this change; it
// waits out its snooze, at most notice's hold cap or eventnotice.Hold.
func wakeNotices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, everywhere bool) error {
	params := river.NewJobListParams().Kinds(notice.JobKind, eventnotice.Kind).States(rivertype.JobStateScheduled)
	if !everywhere {
		params = params.Where("args->>'merchant_id' = @merchant_id", river.NamedArgs{"merchant_id": merchantID.String()})
	}
	err := db.WakeRiverJobsWith(ctx, q, params, func(*rivertype.JobRow) error { return nil })
	if errors.Is(err, db.ErrNoRiverProducer) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wake held notices: %w", err)
	}
	return nil
}

// settle closes the merchant's finding of cause once the cause no longer
// holds there (raised writes may still hold the system's work).
func settle(ctx context.Context, q *gen.Queries, mid uuid.UUID, cause Cause, now time.Time) error {
	held := false
	if cause.MerchantControl() {
		var err error
		if held, err = InForce(ctx, q, mid, cause, now, false); err != nil {
			return err
		}
	}
	if t := cause.FindingType(); t != "" && !held {
		if _, err := findings.Resolve(ctx, q, mid, t, pspOf(cause), string(cause)); err != nil {
			return fmt.Errorf("close its finding: %w", err)
		}
	}
	return nil
}

func pspOf(c Cause) *uuid.UUID {
	if psp, ok := c.PSP(); ok {
		return &psp
	}
	return nil
}

// Raise opens, or observes again, cause's finding with its impact: how many
// operations wait on it, by type. subject names another item it holds (a
// held renewal, a held ending) with its own facts; empty is the cause itself.
// A cause no person fixes raises nothing.
func Raise(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, subject string, facts map[string]any) error {
	t := cause.FindingType()
	if t == "" {
		return nil
	}
	impact, err := Impact(ctx, q, merchantID, cause)
	if err != nil {
		return err
	}
	evidence := impact.into(map[string]any{"cause": string(cause)})
	for k, v := range facts {
		evidence[k] = v
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	action := Remedy(cause)
	_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: t, PspID: pspOf(cause), CauseKey: string(cause),
		SubjectKey: subject, Status: findings.StatusRequiresReview, RecommendedAction: &action, Evidence: raw})
	if err != nil {
		return fmt.Errorf("raise %s: %w", cause, err)
	}
	return nil
}

// RaiseOnce raises cause's finding unless it is open: the first work a cause
// blocks opens it, and a read counts what waits on it then (Current). A
// trip's finding is its hold's own, an orphan cause's its records'.
func RaiseOnce(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause) error {
	t := cause.FindingType()
	if t == "" || cause.Kind() == KindBreaker || cause.Orphans() {
		return nil
	}
	open, err := q.CauseFindingOpen(ctx, gen.CauseFindingOpenParams{MerchantID: merchantID, FindingType: t, PspID: pspOf(cause), CauseKey: string(cause)})
	if err != nil || open {
		return err
	}
	return Raise(ctx, q, merchantID, cause, "", nil)
}

// Waiting is what waits on a cause: operations by type, and PSP reads.
type Waiting struct {
	Operations int64            `json:"operations"`
	ByType     map[string]int64 `json:"by_type"`
	Reads      int64            `json:"reads"`
}

// Impact is the merchant's operations blocked on cause, by type, and its
// subscriptions whose read is blocked on it.
func Impact(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause) (Waiting, error) {
	rows, err := q.CountBlockedOperations(ctx, gen.CountBlockedOperationsParams{MerchantID: merchantID, Cause: string(cause)})
	if err != nil {
		return Waiting{}, fmt.Errorf("count what waits on %s: %w", cause, err)
	}
	out := Waiting{ByType: map[string]int64{}}
	for _, r := range rows {
		out.Operations += r.Operations
		out.ByType[r.IntentType] = r.Operations
	}
	if out.Reads, err = q.CountBlockedReads(ctx, gen.CountBlockedReadsParams{MerchantID: merchantID, Cause: string(cause)}); err != nil {
		return Waiting{}, fmt.Errorf("count the reads waiting on %s: %w", cause, err)
	}
	return out, nil
}

// into sets w as evidence's impact.
func (w Waiting) into(evidence map[string]any) map[string]any {
	evidence["operations"], evidence["by_type"], evidence["reads"] = w.Operations, w.ByType, w.Reads
	return evidence
}

// Current is an open finding's evidence as a read answers it: a cause's
// finding counts what waits on its cause now, where the block that opened it
// counted only what waited then. Any other finding's evidence is returned as
// it is; a trip's is its hold's own.
func Current(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, findingType, causeKey string, evidence map[string]any) (map[string]any, error) {
	cause, err := Parse(causeKey)
	if err != nil || cause.FindingType() != findingType || cause.Kind() == KindBreaker || cause.Orphans() {
		return evidence, nil
	}
	impact, err := Impact(ctx, q, merchantID, cause)
	if err != nil {
		return evidence, err
	}
	out := maps.Clone(evidence)
	if out == nil {
		out = map[string]any{}
	}
	return impact.into(out), nil
}

// Remedy is what fixes cause, in plain words.
func Remedy(cause Cause) string {
	switch cause.Kind() {
	case KindReadonly:
		return "Provider operations wait for the merchant's readonly writes: raise them (`openrails merchant writes limited` for what a person asked for, `full` for all) once it is safe; they then run at once."
	case KindLimited:
		return "Operations OpenRails initiates wait for the merchant's limited writes: set them full (`openrails merchant writes full`), or approve each pending action, once it is safe; they then run at once."
	case KindRebills:
		return "Charges OpenRails initiates wait while the merchant's rebills are held: release them (`openrails merchant rebills release`) once it is safe; they then run at once."
	case KindDestructive:
		return "Destructive provider operations and endings wait while the merchant's destructive actions are disarmed: review them, then arm (`openrails merchant destructive arm`); they then run at once."
	case KindBreaker:
		return "Destructive actions tripped their breaker: new ones are refused and irreversible provider writes held, a day from the trip unless an authorized operator resets it sooner; held writes then run at once."
	case KindPSPCredentials:
		return "Operations and reads of this PSP wait for credentials it can use: add or correct its credentials; they then run at once."
	case KindSolanaPlanOwner:
		return fmt.Sprintf("Renewal pulls of the Solana plans owned by %s wait, signing nothing: no listed cranker holds that key (removed, or its Transit key rotated). A plan's owner is fixed when it is published: list a cranker holding that key in solana.crankers again; they then run at once.", cause.arg())
	case KindPriceUnmapped:
		return fmt.Sprintf("Provider price %s maps to no price, so what bills it cannot land: map it with a provider price and they land, or ignore this finding if it is not ours.", cause.ref())
	case KindCustomerUnlinked:
		return fmt.Sprintf("Provider customer %s is linked to no customer, so what bills it cannot land: link it (a PSP import's link, or the customer's checkout) and they land.", cause.ref())
	case KindChargeUnknown:
		return fmt.Sprintf("The provider reported events on charge %s, which OpenRails has no record of: they apply once it is recorded. Find where it was taken; nothing was refunded, ended or blocked.", cause.ref())
	case KindSubscriptionUnknown:
		return fmt.Sprintf("The provider reported events on subscription %s, which OpenRails has no record of: they apply once it lands. Find where it was taken; nothing was refunded, ended or blocked.", cause.ref())
	}
	return "Fix the cause; what waits on it then runs at once."
}

// QueueDue runs the merchant's due work now, in the transaction q runs in:
// a change of its controls released the renewals and endings they held,
// which do not wait for the hour.
//
// A burst of changes queues one run; a run already going, which may have
// read before this change, gets one after it.
func QueueDue(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) error {
	args := DueArgs{MerchantID: merchantID}
	opts := args.InsertOpts()
	for range 4 {
		res, err := db.InsertRiverJobWith(ctx, q, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("queue the merchant's due work: %w", err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil || res.Job.State != rivertype.JobStateRunning {
			return nil
		}
		args.After = res.Job.ID
	}
	return fmt.Errorf("queue the merchant's due work: runs already going for merchant %s", merchantID)
}

// DueKind runs one merchant's due work: queued by the hourly pass for each
// merchant with due work, and by a change of its controls, so what waited on
// the switch does not wait for the hour.
const DueKind = "openrails.merchant_due"

// DueArgs names the merchant. After is the run already going when it was
// queued: it may have read before the change that queued this one.
type DueArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	After      int64     `json:"after,omitempty" river:"unique"`
}

func (DueArgs) Kind() string { return DueKind }

// InsertOpts keep one run per merchant waiting.
func (DueArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 3, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}
