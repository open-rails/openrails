package invariants

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

// activeItemKey is the open incident item key held while an invariant has
// violations. Distinct from the incident subject (the invariant name) so
// holds.Truth.Recheck treats the hold as active work and never closes it early.
const activeItemKey = "active"

// EvaluateAndTrip runs the invariant auditor for one merchant at now:
//   - For any violated check with TripHold == true, it raises a critical
//     invariant.violation incident (subject = invariant name, evidence = count
//     and sample IDs). Because invariant.violation carries Hold: HoldsWrites,
//     holds.Check automatically blocks all provider writes for the merchant.
//   - For any TripHold check that now returns 0 violations while an
//     invariant.violation incident is open for it, it auto-resolves that
//     incident, releasing any parked provider writes.
func EvaluateAndTrip(ctx context.Context, database *db.DB, merchantID uuid.UUID, now time.Time) ([]Result, error) {
	auditor := NewAuditor(database)
	results, err := auditor.AuditMerchant(ctx, merchantID, now)
	if err != nil {
		return nil, err
	}
	if err := syncTripwireIncidents(ctx, database, merchantID, now.UTC(), results); err != nil {
		return results, err
	}
	return results, nil
}

func syncTripwireIncidents(ctx context.Context, database *db.DB, merchantID uuid.UUID, now time.Time, results []Result) error {
	mctx := merchantScopeCtx(ctx, merchantID)
	return database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		openHolds, err := database.Gen(ctx).ListOpenHolds(ctx, gen.ListOpenHoldsParams{
			MerchantID:    merchantID,
			MerchantTypes: []string{incidents.InvariantViolation},
		})
		if err != nil {
			return fmt.Errorf("invariants: list open invariant holds: %w", err)
		}
		openSubjects := make(map[string]bool, len(openHolds))
		for _, h := range openHolds {
			openSubjects[h.Subject] = true
		}

		writes := 0
		for _, res := range results {
			if !res.TripHold {
				continue
			}
			if res.ViolationCount > 0 || openSubjects[res.Name] {
				writes++
			}
		}
		if writes == 0 {
			return nil
		}

		return database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			// A concurrent pass could otherwise create a check incident while
			// the batch is collecting the IDs it needs to lock.
			if err := q.LockIncidentKeys(ctx, gen.LockIncidentKeysParams{
				Scope: "openrails.invariants:" + merchantID.String(), Keys: []string{activeItemKey},
			}); err != nil {
				return fmt.Errorf("invariants: lock tripwire pass: %w", err)
			}
			if writes > 1 {
				// Raises share the active item key. Lock all existing check
				// incidents in ID order before raising or resolving any.
				var ids []uuid.UUID
				for _, res := range results {
					if !res.TripHold {
						continue
					}
					row, err := q.GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{
						MerchantID: &merchantID, Type: incidents.InvariantViolation, Subject: res.Name,
					})
					if errors.Is(err, pgx.ErrNoRows) {
						continue
					}
					if err != nil {
						return fmt.Errorf("invariants: find incident for %s: %w", res.Name, err)
					}
					ids = append(ids, row.ID)
				}
				if err := q.LockIncidents(ctx, gen.LockIncidentsParams{MerchantID: &merchantID, Ids: ids}); err != nil {
					return fmt.Errorf("invariants: lock check incidents: %w", err)
				}
			}
			for _, res := range results {
				if !res.TripHold {
					continue
				}
				if res.ViolationCount > 0 {
					evidence, err := json.Marshal(map[string]any{
						"invariant":       res.Name,
						"severity":        string(res.Severity),
						"description":     res.Description,
						"violation_count": res.ViolationCount,
						"sample_ids":      res.SampleIDs,
						"checked_at":      now,
					})
					if err != nil {
						return fmt.Errorf("invariants: marshal evidence for %s: %w", res.Name, err)
					}
					action := fmt.Sprintf(
						"Provider writes are held while invariant %q has %d violation(s); inspect with `openrails audit`, repair the corrupted state, and re-run the health pass.",
						res.Name, res.ViolationCount,
					)
					if _, err := incidents.Raise(ctx, q, incidents.Incident{
						Merchant: merchantID,
						Type:     incidents.InvariantViolation,
						Subject:  res.Name,
						Severity: incidents.Critical,
						Action:   action,
						Evidence: evidence,
					}, incidents.Item{Key: activeItemKey, Body: evidence}); err != nil {
						return fmt.Errorf("invariants: raise hold for %s: %w", res.Name, err)
					}
				} else if openSubjects[res.Name] {
					if _, err := incidents.ResolveBy(ctx, q, merchantID, incidents.InvariantViolation, nil, res.Name, "", "invariant returned zero violations"); err != nil {
						return fmt.Errorf("invariants: resolve hold for %s: %w", res.Name, err)
					}
				}
			}
			return nil
		})
	})
}
