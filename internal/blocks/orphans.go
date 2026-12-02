package blocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/findings"
)

// RaceWindow is how long an event about an object OpenRails has not recorded
// (a void racing its sale, a dispute its charge) waits for the object before
// a person is asked to find it. "Missing" is this deadline passing, never a
// stored state.
const RaceWindow = time.Hour

// FindingUnattributed is a provider subscription naming no plan or no
// customer: no fix of a cause places it, so it is no orphan, but it is
// unplaced like one.
const FindingUnattributed = "life.subscription.unattributed"

// OrphanKind is the provider fact an orphan record keeps.
type OrphanKind string

const (
	// OrphanSubscription is a provider subscription; placing it converges
	// it, which lands it or keeps it under its next cause.
	OrphanSubscription OrphanKind = "subscription"
	// OrphanPrice is an unmapped provider price seen live with nothing on it
	// yet; mapping it places it.
	OrphanPrice OrphanKind = "price"
	// OrphanEvent is a provider event about an object OpenRails has no
	// record of; placing it applies the event again once the object appears.
	OrphanEvent OrphanKind = "event"
	// OrphanTransaction is a provider charge a history read could not place;
	// placing it places it as the history would.
	OrphanTransaction OrphanKind = "transaction"
)

// Orphan is a provider fact with no home in OpenRails, kept as a record of
// its cause's finding: its subject is Kind:Ref, its evidence Facts and what
// placing it again needs. Facts carry provider ids, amounts and codes, never
// a person's name, email, address or network address: a keeper passes the
// fields its placement reads.
type Orphan struct {
	Cause Cause
	Kind  OrphanKind
	// Ref names the fact at its provider: a subscription's rail key, a price,
	// an event's id.
	Ref string
	// Rail is the PSP's rail.
	Rail  string
	Facts map[string]any
	// RaceEnds, set, is an event about an object it may have raced: until
	// then its record needs no person.
	RaceEnds time.Time
	// Severity escalates the record above its finding type's.
	Severity string
}

// Subject is the orphan's record.
func (o Orphan) Subject() string { return OrphanSubject(o.Kind, o.Ref) }

// OrphanSubject is the record of a fact of kind named ref.
func OrphanSubject(kind OrphanKind, ref string) string { return string(kind) + ":" + ref }

// UnplacedFindingTypes are the findings whose records hold a provider fact
// unplaced: the orphan types and life.subscription.unattributed.
func UnplacedFindingTypes() []string { return append(OrphanFindingTypes(), FindingUnattributed) }

// ErrCauseFixed is an orphan whose cause no longer holds as it is kept: its
// keeper places it again instead.
var ErrCauseFixed = errors.New("orphan: its cause no longer holds; place it again")

// Keep records o under its cause's finding, in the transaction q runs in; a
// cause fixed meanwhile is ErrCauseFixed. It takes no lock: a keep and a fix
// racing past each other leave a record the recheck of the open orphan
// causes places, or, for an event, its race's end. A fact has one cause, so
// the record leaves the PSP's other unplaced findings. A dismissed record
// still stores what it is seen with (findings.Spec.Kept).
func Keep(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, o Orphan) error {
	psp, ok := o.Cause.PSP()
	if !o.Cause.Orphans() || !ok || o.Kind == "" || o.Ref == "" {
		return fmt.Errorf("keep %s %q of %s: incomplete orphan", o.Kind, o.Ref, o.Cause)
	}
	if in, err := InForce(ctx, q, merchantID, o.Cause, time.Time{}, true); err != nil {
		return err
	} else if !in {
		return ErrCauseFixed
	}
	evidence := maps.Clone(o.Facts)
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidence["orphan"], evidence["ref"], evidence["cause"] = o.Kind, o.Ref, string(o.Cause)
	if o.Rail != "" {
		evidence["rail"] = o.Rail
	}
	status := findings.StatusRequiresReview
	if !o.RaceEnds.IsZero() {
		status, evidence["race_ends_at"] = findings.StatusReconcileRequired, o.RaceEnds.UTC()
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	action := Remedy(o.Cause)
	row, err := findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: o.Cause.FindingType(), PspID: &psp,
		CauseKey: string(o.Cause), SubjectKey: o.Subject(), Status: status, Severity: o.Severity, RecommendedAction: &action, Evidence: raw})
	if err != nil {
		return fmt.Errorf("keep %s under %s: %w", o.Subject(), o.Cause, err)
	}
	if _, err := ClearOrphan(ctx, q, merchantID, psp, o.Subject(), row.ID); err != nil {
		return err
	}
	if !o.RaceEnds.IsZero() {
		return queuePlace(ctx, q, merchantID, o.Cause, RaceWindow)
	}
	return nil
}

// ClearOrphan clears a fact's records from the PSP's unplaced findings
// (UnplacedFindingTypes), but finding keep (uuid.Nil keeps none), in the
// transaction q runs in: it was placed, the provider ended it, or another
// cause holds it now. A finding whose last record it was closes.
func ClearOrphan(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, subject string, keep uuid.UUID) (int64, error) {
	n, err := findings.ClearWith(ctx, q, merchantID, func(q *gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
		return q.ListOrphanRecords(ctx, gen.ListOrphanRecordsParams{MerchantID: merchantID, FindingTypes: UnplacedFindingTypes(),
			SubjectKey: subject, PspID: psp, KeepID: keep})
	})
	if err != nil {
		return 0, fmt.Errorf("clear orphan %s: %w", subject, err)
	}
	return n, nil
}

// Landed is a provider subscription (its rail key) landing on psp, in its
// insert's transaction: its unplaced records clear, and the events kept
// waiting for it are placed. Each is an index probe; nothing is locked
// unless a record is there.
func Landed(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, railKey string) error {
	if _, err := ClearOrphan(ctx, q, merchantID, psp, OrphanSubject(OrphanSubscription, railKey), uuid.Nil); err != nil {
		return err
	}
	return appeared(ctx, q, merchantID, SubscriptionUnknown(psp, railKey))
}

// Charged is a provider charge recorded on psp, in its insert's transaction:
// the events kept waiting for it are placed.
func Charged(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, ref string) error {
	return appeared(ctx, q, merchantID, ChargeUnknown(psp, ref))
}

// appeared places the events kept for an unknown object once it is
// recorded, when its cause's finding holds one to place (one index probe). An event
// kept as the object is recorded, unseen here, is placed at its race's end.
func appeared(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause) error {
	psp, _ := cause.PSP()
	placeable, err := q.CausePlaceable(ctx, gen.CausePlaceableParams{MerchantID: merchantID, FindingType: cause.FindingType(), PspID: psp, CauseKey: string(cause)})
	if err != nil || !placeable {
		return err
	}
	return queuePlace(ctx, q, merchantID, cause, 0)
}

// PlaceKind places the orphans of one cause again.
const PlaceKind = "openrails.orphans_place"

// PlaceArgs names the cause whose orphans a job places. After is a run
// already going when it was queued, which may have read before: it waits
// for it, so one cause is placed by one run at a time.
type PlaceArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	Cause      string    `json:"cause" river:"unique"`
	After      int64     `json:"after,omitzero" river:"unique"`
}

func (PlaceArgs) Kind() string { return PlaceKind }

// PlaceAttempts is how often a placement is tried before what it could not
// place asks a person.
const PlaceAttempts = 10

// InsertOpts keep one placement of a cause waiting.
func (PlaceArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: PlaceAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRetryable, rivertype.JobStateRunning, rivertype.JobStateScheduled}}}
}

// queuePlace places the cause's orphans again after delay, in the
// transaction q runs in: one sleeping later runs now instead, and one waiting
// to retry keeps its backoff.
func queuePlace(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, delay time.Duration) error {
	args := PlaceArgs{MerchantID: merchantID, Cause: string(cause)}
	opts := args.InsertOpts()
	var at time.Time
	if delay > 0 {
		at = time.Now().Add(delay)
		opts.ScheduledAt = at
	}
	for range 4 {
		res, err := db.InsertRiverJobWith(ctx, q, args, &opts)
		if errors.Is(err, db.ErrNoRiverProducer) {
			// A host tool without a job queue: the recheck of the open
			// orphan causes places it.
			return nil
		}
		if err != nil {
			return fmt.Errorf("place the orphans of %s: %w", cause, err)
		}
		if res == nil || !res.UniqueSkippedAsDuplicate || res.Job == nil {
			return nil
		}
		switch res.Job.State {
		case rivertype.JobStateRunning:
			args.After = res.Job.ID
		case rivertype.JobStateScheduled:
			if res.Job.ScheduledAt.After(at) {
				_, err := db.RetryRiverJobWith(ctx, q, res.Job.ID)
				return err
			}
			return nil
		default:
			return nil
		}
	}
	return fmt.Errorf("place the orphans of %s: runs already going", cause)
}

// OrphanFacts is an orphan record's evidence as Keep wrote it.
type OrphanFacts struct {
	Kind   OrphanKind `json:"orphan"`
	Ref    string     `json:"ref"`
	Rail   string     `json:"rail"`
	Status string     `json:"status"`
	// A subscription's provider id, where Ref is its rail key.
	Subscription string `json:"subscription"`
	// An event's: its type and the fields of its body its handler reads.
	EventType string          `json:"event_type"`
	Event     json.RawMessage `json:"event"`
	// A transaction's, as the provider's report states it, less personal
	// fields.
	Transaction json.RawMessage `json:"transaction"`
	// RaceEnds is when a racing event's object is missing.
	RaceEnds time.Time `json:"race_ends_at"`
}

// PlaceRecords pages the open records of the merchant's finding of cause to
// place, in subject order: one a placement gave up on (Unplaceable) waits for
// a person, or for the provider to report it again.
func PlaceRecords(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, after string, limit int32) ([]gen.BillingOperatorFindingRecord, error) {
	psp, _ := cause.PSP()
	return q.ListCauseRecords(ctx, gen.ListCauseRecordsParams{MerchantID: merchantID, FindingType: cause.FindingType(), PspID: psp,
		CauseKey: string(cause), After: after, RowLimit: limit})
}

// Raced asks a person to find a racing orphan's object: its race is over and
// the object is still unknown. Its finding alerts. A record seen or placed
// since it was read is left as it is.
func Raced(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, r gen.BillingOperatorFindingRecord) error {
	return review(ctx, q, merchantID, cause, r, nil)
}

// Unplaceable asks a person about an orphan its placement failed on until
// its attempts ran out: its object is recorded, yet applying it fails. It is
// not placed again until the provider reports it again.
func Unplaceable(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, r gen.BillingOperatorFindingRecord, why error) error {
	return review(ctx, q, merchantID, cause, r, map[string]any{"placement_error": why.Error()})
}

// review raises r again as needing a person, with extra in its evidence,
// unless it changed since it was read.
func review(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cause Cause, r gen.BillingOperatorFindingRecord, extra map[string]any) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		if err := q.LockFindings(ctx, gen.LockFindingsParams{MerchantID: merchantID, FindingIds: []uuid.UUID{r.FindingID}}); err != nil {
			return err
		}
		now, err := q.GetFindingRecord(ctx, gen.GetFindingRecordParams{MerchantID: merchantID, FindingID: r.FindingID, SubjectKey: r.SubjectKey})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if now.ClearedAt != nil || !now.LastSeenAt.Equal(r.LastSeenAt) {
			return nil
		}
		evidence := map[string]any{}
		if len(now.Evidence) > 0 {
			if err := json.Unmarshal(now.Evidence, &evidence); err != nil {
				return err
			}
		}
		delete(evidence, "status")
		delete(evidence, "recommended_action")
		maps.Copy(evidence, extra)
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		psp, _ := cause.PSP()
		action := Remedy(cause)
		_, err = findings.Raise(ctx, q, findings.Observation{MerchantID: merchantID, FindingType: cause.FindingType(), PspID: &psp,
			CauseKey: string(cause), SubjectKey: r.SubjectKey, Status: findings.StatusRequiresReview, RecommendedAction: &action, Evidence: raw})
		return err
	})
}

// Placed clears one orphan record its placement placed, unless it was seen
// again since it was read, and drops its kept body.
func Placed(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, r gen.BillingOperatorFindingRecord) error {
	return db.Atomic(ctx, q, func(q *gen.Queries) error {
		n, err := findings.ClearWith(ctx, q, merchantID, func(*gen.Queries) ([]gen.BillingOperatorFindingRecord, error) {
			return []gen.BillingOperatorFindingRecord{r}, nil
		})
		if err != nil || n == 0 {
			return err
		}
		return q.RedactKeptFacts(ctx, gen.RedactKeptFactsParams{MerchantID: merchantID, FindingID: r.FindingID, SubjectKey: r.SubjectKey})
	})
}

// ExpireKeptFacts drops the kept bodies of the merchant's orphan records last
// seen before cutoff, a batch at a time, in the transaction q runs in: an
// open one clears (its finding closing with its last), a dismissed one keeps
// its keys. It answers how many it dropped.
func ExpireKeptFacts(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, cutoff time.Time, limit int32) (int64, error) {
	rows, err := q.ListExpiredKeptFacts(ctx, gen.ListExpiredKeptFactsParams{MerchantID: merchantID, Cutoff: cutoff, RowLimit: limit})
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	var open []gen.BillingOperatorFindingRecord
	for _, r := range rows {
		if r.ClearedAt == nil {
			open = append(open, r)
		}
	}
	if _, err := findings.ClearWith(ctx, q, merchantID, func(*gen.Queries) ([]gen.BillingOperatorFindingRecord, error) { return open, nil }); err != nil {
		return 0, err
	}
	for _, r := range rows {
		if err := q.RedactKeptFacts(ctx, gen.RedactKeptFactsParams{MerchantID: merchantID, FindingID: r.FindingID, SubjectKey: r.SubjectKey}); err != nil {
			return 0, err
		}
	}
	return int64(len(rows)), nil
}

// ImportHolds reports whether the PSP's import holds a provider subscription
// in its review queue: the PSP's latest import that has not failed, not yet
// applied, staged it unlanded. It is the import's, not an orphan, until the
// import's Apply, failure or deletion hands it over. It share-locks that
// import, so in a transaction that then keeps or clears the subscription's
// records it waits for a hand-off in flight.
func ImportHolds(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, subscriptionRef string) (bool, error) {
	latest, err := q.LockLatestPSPImport(ctx, gen.LockLatestPSPImportParams{MerchantID: merchantID, PspID: psp})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	switch latest.Status {
	case "pulling", "pulled", "applying":
	default:
		return false, nil
	}
	rail := ""
	if latest.Rail != nil {
		rail = *latest.Rail
	}
	return q.ImportStagedUnlanded(ctx, gen.ImportStagedUnlandedParams{MerchantID: merchantID, ImportID: latest.ID, PspID: psp, Rail: rail, SubscriptionRef: subscriptionRef})
}

// SyncPrice keeps an unmapped provider price's own record true to it, in the
// transaction q runs in: one seen first live and unmapped (raise) is kept, a
// retired one leaves. What bills it stays; a mapping releases it all.
func SyncPrice(ctx context.Context, q *gen.Queries, merchantID, psp uuid.UUID, ref string, raise bool) error {
	if ref == "" {
		return nil
	}
	obj, err := q.GetProviderCatalogObject(ctx, gen.GetProviderCatalogObjectParams{MerchantID: merchantID, PspID: psp, Kind: "price", Ref: ref})
	switch {
	case err == nil && obj.Retired:
		_, err := ClearOrphan(ctx, q, merchantID, psp, OrphanSubject(OrphanPrice, ref), uuid.Nil)
		return err
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	case !raise:
		return nil
	}
	err = Keep(ctx, q, merchantID, Orphan{Cause: PriceUnmapped(psp, ref), Kind: OrphanPrice, Ref: ref, Facts: map[string]any{"price": ref}})
	if errors.Is(err, ErrCauseFixed) {
		return nil
	}
	return err
}
