package signals

import (
	"context"
	"slices"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

// The payment signals read the metrics measures the console's health page
// reads, so both agree on every number. Each is by PSP and owner.

// credentialCodes are NMI's answers about our own account (410 invalid
// merchant configuration, 411 inactive merchant account).
var credentialCodes = []string{"410", "411"}

// renewalRefusalCodes are NMI's refusals of an engine renewal for our
// request (440, 441 processor format, 460 processor feature): the renewal is
// held and retried without dunning.
var renewalRefusalCodes = []string{"440", "441", "460"}

// codeMeanings say what each refusal code asks the operator to fix.
var codeMeanings = map[string]string{
	"410": "invalid merchant configuration",
	"411": "inactive merchant account",
	"440": "processor format error",
	"441": "invalid transaction information",
	"460": "processor feature not available",
}

// funnel is a funnel measure split by one of its dimensions: failed values
// out of counted ones.
type funnel struct {
	measure, by     string
	failed, counted []string
}

var (
	// A processor outage is a system error, not card testing: errors are
	// left out of the new-card decline rate.
	attemptFunnel = funnel{measure: "attempts", by: "outcome", failed: []string{"declined", "refused"},
		counted: []string{"approved", "declined", "refused"}}
	rebillFunnel = funnel{measure: "rebills", by: "first_outcome", failed: []string{"declined", "refused", "error", "missed"},
		counted: []string{"approved", "declined", "refused", "error", "missed"}}
)

func newCardDeclines(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error) {
	return shares(ctx, d, attemptFunnel, map[string][]string{"kind": {"verify", "initial"}, "card_entry": {"new"}}, from, to, now)
}

func rebillFailures(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error) {
	return shares(ctx, d, rebillFunnel, nil, from, to, now)
}

// systemErrors: attempts our side or our processor refused, of all.
func systemErrors(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error) {
	rows, err := metricRows(ctx, d, metrics.Query{Measures: []string{"attempts"}, By: []string{"psp", "owner", "rail", "response_code", "outcome", "decline_cause"}}, from, to, now)
	if err != nil {
		return nil, err
	}
	out := map[string]Value{}
	for _, r := range rows {
		k, n := pspOwner(r), count(r["attempts"])
		v := out[k]
		v.Of += n
		if systemError(str(r["rail"]), str(r["response_code"]), str(r["outcome"]), str(r["decline_cause"])) {
			v.N += n
		}
		out[k] = v
	}
	return out, nil
}

func credentialRefusals(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error) {
	return attempts(ctx, d, map[string][]string{"rail": {"nmi"}, "response_code": credentialCodes}, from, to, now)
}

func renewalRefusals(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error) {
	return attempts(ctx, d, map[string][]string{"rail": {"nmi"}, "owner": {"engine"}, "response_code": renewalRefusalCodes,
		"kind": {"rebill", "dunning_retry", "customer_retry"}}, from, to, now)
}

// attempts counts the attempts filters admit, by their response code.
func attempts(ctx context.Context, d *db.DB, filters map[string][]string, from, to, now time.Time) (map[string]Value, error) {
	rows, err := metricRows(ctx, d, metrics.Query{Measures: []string{"attempts"}, By: []string{"psp", "owner", "response_code"}, Filters: filters}, from, to, now)
	if err != nil {
		return nil, err
	}
	out := map[string]Value{}
	for _, r := range rows {
		k, n := pspOwner(r), count(r["attempts"])
		v := out[k]
		if v.Codes == nil {
			v.Codes = map[string]int64{}
		}
		v.N += n
		v.Codes[str(r["response_code"])] += n
		out[k] = v
	}
	return out, nil
}

// shares runs f over [from, to).
func shares(ctx context.Context, d *db.DB, f funnel, filters map[string][]string, from, to, now time.Time) (map[string]Value, error) {
	rows, err := metricRows(ctx, d, metrics.Query{Measures: []string{f.measure}, By: []string{"psp", "owner", f.by}, Filters: filters}, from, to, now)
	if err != nil {
		return nil, err
	}
	out := map[string]Value{}
	for _, r := range rows {
		value := str(r[f.by])
		if !slices.Contains(f.counted, value) {
			continue
		}
		k, n := pspOwner(r), count(r[f.measure])
		v := out[k]
		v.Of += n
		if slices.Contains(f.failed, value) {
			v.N += n
		}
		out[k] = v
	}
	return out, nil
}

// metricRows runs one metrics query over [from, to) for the merchant on ctx
// and returns its rows by column name.
func metricRows(ctx context.Context, d *db.DB, q metrics.Query, from, to, now time.Time) ([]map[string]any, error) {
	q.Range = &metrics.QueryRange{From: from.UTC().Format(time.RFC3339), To: to.UTC().Format(time.RFC3339)}
	plan, verr := metrics.ValidateAt(&q, now)
	if verr != nil {
		return nil, verr
	}
	res, err := metrics.NewService(d).Execute(ctx, plan)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(res.Rows))
	for _, row := range res.Rows {
		m := make(map[string]any, len(row))
		for i, c := range res.Columns {
			m[c.Name] = row[i]
		}
		out = append(out, m)
	}
	return out, nil
}

// pspOwner is a row's subject: its PSP and who ran the attempt.
func pspOwner(r map[string]any) string {
	psp, owner := str(r["psp"]), str(r["owner"])
	if psp == "" {
		return owner
	}
	return psp + ":" + owner
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// count is a count measure's cell.
func count(v any) int64 {
	n, _ := v.(int64)
	return n
}

// systemError: a refusal of ours or our processor's, not the card's: a
// processing failure, our configuration, a malformed or duplicate request.
// When a rail response code is present and mapped, it is read from the rail's
// own code so an issuer's malfunction behind a generic rail decline (e.g. NMI
// 200 with issuer code 96) is not blamed on our processor. When response_code
// is empty or unmapped (e.g. network timeouts, vault capture errors), the
// recorded outcome / decline_cause is used directly.
func systemError(rail, code, outcome, declineCause string) bool {
	if code == "" {
		return isSystemErrorOutcome(outcome, declineCause)
	}
	reason := decline.Classify(rail, code).Reason
	switch reason {
	case billing.DeclineMerchantConfig, billing.DeclineInvalidRequest, billing.DeclineDuplicateTransaction:
		return true
	case billing.DeclineUnknown:
		return isSystemErrorOutcome(outcome, declineCause)
	}
	return decline.CauseOf(reason) == billing.DeclineCauseProcessing
}

func isSystemErrorOutcome(outcome, declineCause string) bool {
	switch billing.AttemptOutcome(outcome) {
	case billing.AttemptError, billing.AttemptRefused:
		return true
	}
	switch billing.DeclineCause(declineCause) {
	case billing.DeclineCauseProcessing, billing.DeclineCauseMerchant:
		return true
	}
	return false
}
