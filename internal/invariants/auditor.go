package invariants

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// DefaultSampleLimit caps how many violating row IDs each check returns.
const DefaultSampleLimit = 10

// Result is the structured outcome of running one invariant check for a merchant.
type Result struct {
	Name           string             `json:"name"`
	Severity       incidents.Severity `json:"severity"`
	Description    string             `json:"description"`
	ViolationCount int64              `json:"violation_count"`
	SampleIDs      []string           `json:"sample_ids"`
	TripHold       bool               `json:"trip_hold"`
}

// MerchantReport groups one merchant's invariant audit results.
type MerchantReport struct {
	MerchantID   uuid.UUID `json:"merchant_id"`
	MerchantSlug string    `json:"merchant_slug"`
	Environment  string    `json:"environment,omitempty"`
	Results      []Result  `json:"results"`
}

// Auditor runs read-only PostgreSQL invariant checks per merchant or across all
// active merchants.
type Auditor struct {
	DB          *db.DB
	Checks      []Check
	SampleLimit int
}

// NewAuditor constructs an Auditor with the full core invariant catalog.
func NewAuditor(database *db.DB) *Auditor {
	return &Auditor{
		DB:          database,
		Checks:      AllChecks(),
		SampleLimit: DefaultSampleLimit,
	}
}

func (a *Auditor) checks() []Check {
	if len(a.Checks) > 0 {
		return a.Checks
	}
	return AllChecks()
}

func (a *Auditor) sampleLimit() int {
	if a.SampleLimit > 0 {
		return a.SampleLimit
	}
	return DefaultSampleLimit
}

// AuditMerchant runs every configured invariant check read-only for merchantID
// at instant now.
func (a *Auditor) AuditMerchant(ctx context.Context, merchantID uuid.UUID, now time.Time) ([]Result, error) {
	if a == nil || a.DB == nil {
		return nil, fmt.Errorf("invariants: auditor requires a database")
	}
	if merchantID == uuid.Nil {
		return nil, fmt.Errorf("invariants: merchant ID is required")
	}
	if now.IsZero() {
		return nil, fmt.Errorf("invariants: now timestamp is required")
	}
	now = now.UTC()
	checks := a.checks()
	limit := a.sampleLimit()
	results := make([]Result, 0, len(checks))

	mctx := merchantScopeCtx(ctx, merchantID)
	err := a.DB.RunInMerchantConn(mctx, func(ctx context.Context) error {
		qx := a.DB.ReadQx(ctx)
		for _, chk := range checks {
			var count int64
			var samples []string
			var rowErr error
			if chk.NeedsNow {
				rowErr = qx.QueryRow(ctx, chk.SQL, merchantID, now, limit).Scan(&count, &samples)
			} else {
				rowErr = qx.QueryRow(ctx, chk.SQL, merchantID, limit).Scan(&count, &samples)
			}
			if rowErr != nil {
				return fmt.Errorf("invariants: check %s: %w", chk.Name, rowErr)
			}
			if samples == nil {
				samples = []string{}
			}
			results = append(results, Result{
				Name:           chk.Name,
				Severity:       chk.Severity,
				Description:    chk.Description,
				ViolationCount: count,
				SampleIDs:      samples,
				TripHold:       chk.TripHold,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// AuditAll runs every configured invariant check across all active, non-deleted
// merchants in slug order.
func (a *Auditor) AuditAll(ctx context.Context, now time.Time) ([]MerchantReport, error) {
	if a == nil || a.DB == nil {
		return nil, fmt.Errorf("invariants: auditor requires a database")
	}
	activeIDs, err := a.DB.ReadGenDirectory().ListActiveMerchantIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("invariants: list active merchants: %w", err)
	}
	activeSet := make(map[uuid.UUID]bool, len(activeIDs))
	for _, id := range activeIDs {
		activeSet[id] = true
	}
	allRows, err := a.DB.ReadGenDirectory().ListAuditMerchants(ctx)
	if err != nil {
		return nil, fmt.Errorf("invariants: list audit merchants: %w", err)
	}
	reports := make([]MerchantReport, 0, len(activeIDs))
	for _, row := range allRows {
		if !activeSet[row.ID] {
			continue
		}
		m, err := a.DB.ReadGenDirectory().GetLiveMerchant(ctx, row.ID)
		if err != nil {
			return nil, fmt.Errorf("invariants: merchant %s (%s): %w", row.Slug, row.ID, err)
		}
		res, err := a.AuditMerchant(ctx, row.ID, now)
		if err != nil {
			return nil, fmt.Errorf("invariants: merchant %s (%s): %w", row.Slug, row.ID, err)
		}
		reports = append(reports, MerchantReport{
			MerchantID:   row.ID,
			MerchantSlug: row.Slug,
			Environment:  m.Environment,
			Results:      res,
		})
	}
	return reports, nil
}

// ShouldFail reports whether any result violates the failure policy:
// critical/high violations always fail; medium/low fail when strict is true.
func ShouldFail(results []Result, strict bool) bool {
	for _, r := range results {
		if r.ViolationCount <= 0 {
			continue
		}
		if strict || r.Severity == incidents.Critical || r.Severity == incidents.High {
			return true
		}
	}
	return false
}

func merchantScopeCtx(ctx context.Context, merchantID uuid.UUID) context.Context {
	id := billing.MerchantID(merchantID)
	if cur, ok := merchant.FromContext(ctx); ok && cur == id {
		return ctx
	}
	return db.ForMerchant(ctx, id)
}
