package disputes

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	// Threshold prefixes the disputes subject of a PSP's ratio at a
	// program's warning or excessive level in a month.
	Threshold = jobargs.DisputeThreshold
	// CustomerReview is the disputes subject asking staff to review the
	// customers a chargeback was filed against, an item each: only the
	// disputed card is blocked.
	CustomerReview = "customer_review"
)

// Evaluate settles the findings of psp's programs in the current month, and
// once a month has ended its open findings on the whole of it, then alerts
// on the customer reviews waiting.
func (s *Service) Evaluate(ctx context.Context, psp uuid.UUID) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	current := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	months := []time.Time{current}
	open, err := s.DB.Gen(ctx).ListOpenThresholdIncidents(ctx, gen.ListOpenThresholdIncidentsParams{MerchantID: mid.UUID(), PspID: psp})
	if err != nil {
		return fmt.Errorf("list open dispute thresholds: %w", err)
	}
	for _, subject := range open {
		parts := strings.Split(subject, ":")
		month, err := time.Parse("2006-01", parts[len(parts)-1])
		if err == nil && month.Before(current) && !slices.Contains(months, month) {
			months = append(months, month)
		}
	}
	for _, month := range months {
		standings, err := s.standings(ctx, mid, &psp, month)
		if err != nil {
			return err
		}
		for _, st := range standings {
			subject := thresholdSubject(psp, st.Program, st.Month)
			if st.Level == billing.DisputeLevelNone {
				if _, err := incidents.Resolve(ctx, s.DB.Gen(ctx), mid.UUID(), incidents.DisputesReview, &psp, Threshold+subject); err != nil {
					return fmt.Errorf("resolve dispute threshold %s: %w", subject, err)
				}
				continue
			}
			if err := incidents.RaiseOn(ctx, s.DB, thresholdIncident(subject, st)); err != nil {
				return fmt.Errorf("raise dispute threshold %s: %w", subject, err)
			}
		}
	}
	return nil
}

func thresholdSubject(psp uuid.UUID, program billing.DisputeProgram, month time.Time) string {
	return strings.Join([]string{billing.PSPID(psp).String(), string(program), month.Format("2006-01")}, ":")
}

func thresholdIncident(subject string, st billing.DisputeStanding) incidents.Incident {
	severity := incidents.High
	if st.Level != billing.DisputeLevelWarning {
		severity = incidents.Critical
	}
	var reached billing.DisputeThreshold
	for _, t := range st.Thresholds {
		if t.Level == st.Level {
			reached = t
		}
	}
	action := fmt.Sprintf("%s is at %.2f%% in %s, projected over the month, at the %s level (%.2f%%). Find the products, prices and reasons drawing disputes; refund unrecognized charges before they become disputes; check the statement descriptor and the cancellation path.",
		st.Program, st.ProjectedRatio*100, st.Month.Format("January 2006"), st.Level, reached.Ratio*100)
	if !st.FraudReportsVisible && st.Program == billing.ProgramVisaVAMP {
		action += " This rail passes on no fraud reports, so the real ratio is higher."
	}
	psp := st.PSPID.UUID()
	evidence, _ := json.Marshal(map[string]any{
		"psp_id": st.PSPID.String(), "rail": string(st.Rail), "program": string(st.Program), "month": st.Month.Format("2006-01"),
		"count": st.Count, "denominator": st.Denominator, "ratio": st.Ratio, "projected_ratio": st.ProjectedRatio,
		"projected_count": st.ProjectedCount, "level": string(st.Level), "threshold": reached.Ratio,
		"min_count": reached.MinCount, "min_amount": reached.MinAmount, "min_prior_sales": reached.MinPriorSales,
		"source": reached.Source, "fraud_reports_visible": st.FraudReportsVisible,
	})
	return incidents.Incident{Type: incidents.DisputesReview, Subject: Threshold + subject, PSP: &psp, Severity: severity, Action: action, Evidence: evidence}
}

// ListPrograms is every card PSP's standing in each program for the month
// containing at.
func (s *Service) ListPrograms(ctx context.Context, params billing.DisputeProgramListParams) ([]billing.DisputeStanding, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	at := s.now()
	if params.At != nil {
		at = params.At.UTC()
	}
	var psp *uuid.UUID
	if !params.PSPID.IsZero() {
		id := params.PSPID.UUID()
		psp = &id
	}
	return s.standings(ctx, mid, psp, at)
}

// standings evaluates the month containing at as it stands now: projected
// while it runs, whole once it has ended. It reads the records of the days
// the evaluation spans, never a stored count.
func (s *Service) standings(ctx context.Context, mid billing.MerchantID, only *uuid.UUID, at time.Time) ([]billing.DisputeStanding, error) {
	q := s.DB.Gen(ctx)
	var usd moneyutil.Wire
	month := time.Date(at.Year(), at.Month(), 1, 0, 0, 0, 0, time.UTC)
	evaluatedAt := s.now()
	from, to := disputerules.Span(month, evaluatedAt)
	psps, err := q.ListPSPsForMerchant(ctx, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("list PSPs: %w", err)
	}
	reported, err := q.ListPSPsWithDisputes(ctx, mid.UUID())
	if err != nil {
		return nil, fmt.Errorf("list PSPs with disputes: %w", err)
	}
	rows, err := q.ListNetworkActivity(ctx, gen.ListNetworkActivityParams{MerchantID: mid.UUID(), PspID: only, FromAt: from, ToAt: to})
	if err != nil {
		return nil, fmt.Errorf("read network activity: %w", err)
	}
	active := map[uuid.UUID]bool{}
	for _, r := range rows {
		active[r.PspID] = true
	}
	var out []billing.DisputeStanding
	for _, p := range psps {
		// A superseded PSP is evaluated while its charges are still disputed.
		if (only != nil && p.ID != *only) || (p.SupersededAt != nil && !active[p.ID]) {
			continue
		}
		rail := billing.Rail(p.Rail)
		programs := append([]disputerules.Program(nil), disputerules.Programs...)
		if s.Limits != nil {
			if limit, ok := s.Limits(ctx, p.ID); ok {
				programs = append(programs, disputerules.AcquirerProgram(limit))
			}
		}
		for _, program := range programs {
			if !program.Applies(rail) {
				continue
			}
			w := disputerules.WindowFor(month, evaluatedAt, days(rows, p.ID, program.Network))
			st := program.Evaluate(w)
			formatBasis := func(v int64) catalog.Decimal {
				if program.Basis == disputerules.FraudAmount {
					return usd.Amount(v, "USD")
				}
				return catalog.FormatDecimal(v, 0)
			}
			standing := billing.DisputeStanding{PSPID: billing.PSPID(p.ID), Rail: rail, Program: program.ID, Month: month,
				Count: formatBasis(st.Count), Denominator: formatBasis(st.Denominator), Ratio: st.Ratio, ProjectedRatio: st.Projected, ProjectedCount: formatBasis(st.ProjectedCount),
				Level: st.Level, Thresholds: []billing.DisputeThreshold{}, FraudReportsVisible: rail == billing.RailStripe}
			for _, id := range reported {
				standing.DisputesReported = standing.DisputesReported || id == p.ID
			}
			for _, l := range program.InForce(month) {
				standing.Thresholds = append(standing.Thresholds, billing.DisputeThreshold{Level: l.Level, Ratio: float64(l.RatioBPS) / 10_000,
					MinCount: l.MinCount, MinAmount: usd.Amount(l.MinAmountUSD, "USD"), MinPriorSales: l.MinPriorSales, Source: l.Source})
			}
			out = append(out, standing)
		}
	}
	return out, usd.Err
}

// days are one PSP's daily activity on network ("" every network), USD
// amounts only.
func days(rows []gen.ListNetworkActivityRow, psp uuid.UUID, network billing.CardNetwork) map[time.Time]disputerules.Activity {
	out := map[time.Time]disputerules.Activity{}
	for _, r := range rows {
		if r.PspID != psp || (network != "" && disputerules.Network(r.Brand) != network) {
			continue
		}
		a := disputerules.Activity{Sales: r.Sales, Chargebacks: r.Chargebacks, FraudChargebacks: r.FraudChargebacks, FraudReports: r.FraudWarnings}
		if r.Currency == "USD" {
			a.SalesAmountUSD, a.FraudChargebackAmountUSD = r.SalesAmount, r.FraudChargebackAmount
		}
		day := r.DayAt.UTC()
		out[day] = out[day].Add(a)
	}
	return out
}
