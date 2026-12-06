package signals

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/intents"
)

// Condition is when a rule's reading is a problem. Each has a raise level
// and a lower clear level that holds an incident already raised, so a
// reading on the line does not open and close it each pass.
type Condition int

const (
	// Threshold: at least Raise occurrences in the window (Clear once raised).
	Threshold Condition = iota + 1
	// Ratio: more than Raise percent of a volume of at least MinVolume
	// (Clear once raised).
	Ratio
	// Rise: a share at least Raise points above the baseline period's, both
	// over MinVolume (Clear once raised).
	Rise
	// Absence: none in the window where the baseline period's pace expects
	// at least Raise; once raised, it holds until Clear arrive in a window,
	// or until the baseline period holds none either (a source no longer
	// used).
	Absence
)

// Rule is when a signal raises an incident.
type Rule struct {
	// Name is the incident's subject before the signal's: Name:subject.
	Name      string
	Signal    string
	Type      string
	Severity  incidents.Severity
	Window    time.Duration
	Baseline  time.Duration
	Condition Condition
	Raise     int64
	Clear     int64
	MinVolume int64
	// Settle: once raised, a threshold also holds while any hour of the last
	// Settle reached its clear level, so a cause that comes and goes (a
	// forger) opens one episode, not one each time. Counted signals only.
	Settle time.Duration
	// Action is what the operator reads.
	Action func(subject string, r Reading) string
}

// Reading is a rule's signal over its window and over the baseline period
// before it; Peak is a counted signal's most in an hour of the last Settle.
type Reading struct {
	Recent, Baseline Value
	Peak             int64
}

// renewalRefusalWindow outlasts a refused renewal's longest wait between
// sends, so its incident never drops out between them.
var renewalRefusalWindow = intents.MerchantRefusalBackoff.Cap + 2*time.Hour

const (
	day      = 24 * time.Hour
	baseline = 28 * day
)

var rules = []Rule{
	{Name: "rejected", Signal: WebhookRejected, Type: incidents.PSPWebhooks, Window: time.Hour, Condition: Threshold, Raise: 10, Clear: 3, Settle: day,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("%d webhooks to %s failed verification in the last hour: its signing secret differs from the provider's, or someone is sending forged ones. Check the secret at the gateway. It resolves after a day with fewer than 3 in any hour.", r.Recent.N, s)
		}},
	{Name: "drift", Signal: WebhookDrift, Type: incidents.PSPWebhooks, Window: day, Condition: Threshold, Raise: 3, Clear: 1,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("Reads of %s found %d changes in the last day that no webhook announced: its webhooks are not arriving. Check the webhook registration and signing secret at the gateway.", s, r.Recent.N)
		}},
	{Name: "silent", Signal: WebhookAccepted, Type: incidents.PSPWebhooks, Window: day, Baseline: 7 * day, Condition: Absence, Raise: 3, Clear: 1,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("%s sent no webhook in the last day after %d in the week before. Its charges and declines reach OpenRails late: check the webhook registration and signing secret at the gateway.", s, r.Baseline.N)
		}},
	{Name: "new_card_declines", Signal: NewCardDeclines, Type: incidents.PaymentsFailing, Window: day, Baseline: baseline, Condition: Rise, Raise: 10, Clear: 5, MinVolume: 50,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("New-card declines on %s rose to %s over the last day against %s over the 28 days before: look for a purchase regression or card testing.", s, rate(r.Recent), rate(r.Baseline))
		}},
	{Name: "rebill_failures", Signal: RebillFailures, Type: incidents.PaymentsFailing, Window: day, Baseline: baseline, Condition: Rise, Raise: 10, Clear: 5, MinVolume: 50,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("Rebill first attempts on %s failed %s of the time over the last day against %s over the 28 days before: check the PSP and the decline reasons on the payment health page.", s, rate(r.Recent), rate(r.Baseline))
		}},
	{Name: "rebill_failure_rate", Signal: RebillFailures, Type: incidents.PaymentsFailing, Window: day, Condition: Ratio, Raise: 25, Clear: 20, MinVolume: 50,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("Rebill first attempts on %s failed %s of the time over the last day: check the PSP and the decline reasons on the payment health page.", s, rate(r.Recent))
		}},
	{Name: "system_errors", Signal: SystemErrors, Type: incidents.PaymentsFailing, Window: time.Hour, Condition: Ratio, Raise: 2, Clear: 1, MinVolume: 20,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("%d of the last hour's %d attempts on %s failed on a system error: check the PSP's status and our connection to it.", r.Recent.N, r.Recent.Of, s)
		}},
	{Name: "credentials_refused", Signal: CredentialRefusals, Type: incidents.PaymentsFailing, Severity: incidents.Critical, Window: renewalRefusalWindow, Condition: Threshold, Raise: 1, Clear: 1,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("NMI refused our merchant account or credentials on %s in the last %d hours (%s): every charge on it fails. Fix the account with the PSP now.", s, int(renewalRefusalWindow.Hours()), codes(r.Recent))
		}},
	{Name: "renewals_refused", Signal: RenewalRefusals, Type: incidents.PaymentsFailing, Window: renewalRefusalWindow, Condition: Threshold, Raise: 1, Clear: 1,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("NMI refused %d engine renewals on %s in the last %d hours for our request or a processor feature (%s): they are held and retried without dunning until it is fixed. Check the account's processor setup with the PSP.", r.Recent.N, s, int(renewalRefusalWindow.Hours()), codes(r.Recent))
		}},
	{Name: "portal_client_failures", Signal: SignalPortalClientFailure, Type: incidents.PortalDegraded, Window: time.Hour, Condition: Threshold, Raise: 5, Clear: 2,
		Action: func(s string, r Reading) string {
			return fmt.Sprintf("%d client-side payment portal failures for %s in the last hour: check the checkout page, CSP headers, and payment provider scripts. It resolves once fewer than 2 occur in an hour.", r.Recent.N, s)
		}},
}

// Rules lists every rule.
func Rules() []Rule { return slices.Clone(rules) }

// fastRuleNames are the short-window per-merchant rules evaluated on the fast
// cadence alongside deployment-level outage rules.
var fastRuleNames = map[string]bool{
	"system_errors":          true,
	"portal_client_failures": true,
}

// FastRules lists the short-window per-merchant rules evaluated on the fast
// cadence.
func FastRules() []Rule {
	out := make([]Rule, 0, len(fastRuleNames))
	for _, r := range rules {
		if fastRuleNames[r.Name] {
			out = append(out, r)
		}
	}
	return out
}

// Types are the incident types rules raise.
func Types() []string { return ruleTypes(rules) }

// FastTypes are the incident types fast rules raise.
func FastTypes() []string { return ruleTypes(FastRules()) }

func ruleTypes(list []Rule) []string {
	var out []string
	for _, r := range list {
		if !slices.Contains(out, r.Type) {
			out = append(out, r.Type)
		}
	}
	return out
}

func (r Rule) valid() error {
	switch {
	case r.Name == "" || strings.Contains(r.Name, ":") || r.Action == nil:
		return fmt.Errorf("needs a name without ':' and an action")
	case r.Window <= 0:
		return fmt.Errorf("needs a window")
	case r.Condition == Absence && (r.Baseline <= 0 || r.Raise <= 0 || r.Clear <= 0):
		return fmt.Errorf("an absence needs a baseline, the pace it expects and the arrivals that clear it")
	case r.Condition == Absence:
		return nil
	case r.Settle > 0 && (r.Condition != Threshold || !byName[r.Signal].Counted()):
		return fmt.Errorf("only a counted signal's threshold settles")
	case r.Condition == Rise && r.Baseline <= 0:
		return fmt.Errorf("a rise needs a baseline")
	case (r.Condition == Ratio || r.Condition == Rise) && r.MinVolume <= 0:
		return fmt.Errorf("a share needs a minimum volume")
	case r.Condition < Threshold || r.Condition > Absence:
		return fmt.Errorf("unknown condition")
	case r.Clear > r.Raise || r.Raise <= 0:
		return fmt.Errorf("its clear level is at most its raise level")
	}
	return nil
}

// Holds reports whether the rule's condition holds for a reading; raised:
// its incident is open, so the clear level applies.
func (r Rule) Holds(v Reading, raised bool) bool {
	level := r.Raise
	if raised {
		level = r.Clear
	}
	cur, base := v.Recent, v.Baseline
	switch r.Condition {
	case Threshold:
		return cur.N >= level || raised && r.Settle > 0 && v.Peak >= r.Clear
	case Ratio:
		return cur.Of >= r.MinVolume && 100*cur.N > level*cur.Of
	case Rise:
		return cur.Of >= r.MinVolume && base.Of >= r.MinVolume &&
			100*cur.N*base.Of >= (100*base.N+level*base.Of)*cur.Of
	case Absence:
		if raised {
			return cur.N < r.Clear && base.N > 0
		}
		return cur.N == 0 && base.N*int64(r.Window/time.Minute) >= r.Raise*int64(r.Baseline/time.Minute)
	}
	return false
}

// Evaluate raises, or sees again, the merchant's incidents whose rules hold
// at their raise level at now, leaves as last raised those held at their
// clear level, and resolves the rest. An archived PSP's signals are not
// evaluated: its incidents resolve.
func Evaluate(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time, archived map[uuid.UUID]bool) error {
	return evaluateRules(ctx, d, merchant, now, archived, rules)
}

// EvaluateFast evaluates only the short-window per-merchant rules
// (system_errors and portal_client_failures) for fast outage detection.
func EvaluateFast(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time, archived map[uuid.UUID]bool) error {
	return evaluateRules(ctx, d, merchant, now, archived, FastRules())
}

func evaluateRules(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time, archived map[uuid.UUID]bool, list []Rule) error {
	q := d.Gen(ctx)
	for _, r := range list {
		readings, err := r.read(ctx, d, merchant, now)
		if err != nil {
			return fmt.Errorf("rule %s: %w", r.Name, err)
		}
		prefix := r.Name + ":"
		raised, err := q.ListRuleIncidents(ctx, gen.ListRuleIncidentsParams{MerchantID: merchant, Type: r.Type, Prefix: prefix})
		if err != nil {
			return fmt.Errorf("rule %s: open incidents: %w", r.Name, err)
		}
		open := map[string]bool{}
		for _, subject := range raised {
			open[strings.TrimPrefix(subject, prefix)] = true
		}
		subjects := make([]string, 0, len(readings)+len(open))
		for s := range readings {
			subjects = append(subjects, s)
		}
		for s := range open {
			if _, ok := readings[s]; !ok {
				subjects = append(subjects, s)
			}
		}
		slices.Sort(subjects)
		for _, s := range subjects {
			v := readings[s]
			if psp := pspOf(s); psp != nil && archived[*psp] {
				v = Reading{}
			}
			switch {
			case r.Holds(v, false):
				err = r.raise(ctx, q, merchant, s, v)
			case !open[s] || r.Holds(v, true):
				// Not raised, or held at its clear level as last raised.
			default:
				_, err = incidents.Resolve(ctx, q, merchant, r.Type, pspOf(s), prefix+s)
			}
			if err != nil {
				return fmt.Errorf("rule %s on %s: %w", r.Name, s, err)
			}
		}
	}
	return nil
}

// read is the rule's readings at now by subject. A counted signal's window
// is whole hours, the hours holding its start and now included.
func (r Rule) read(ctx context.Context, d *db.DB, merchant uuid.UUID, now time.Time) (map[string]Reading, error) {
	s := byName[r.Signal]
	out := map[string]Reading{}
	if s.Counted() {
		from := now.Add(-r.Window).Truncate(time.Hour)
		baseline, peak := from.Add(-r.Baseline), now.Add(-r.Settle).Truncate(time.Hour)
		since := baseline
		if peak.Before(since) {
			since = peak
		}
		rows, err := d.Gen(ctx).SumSignal(ctx, gen.SumSignalParams{MerchantID: merchant, Signal: s.Name,
			WindowFrom: from, BaselineFrom: baseline, PeakFrom: peak, Since: since, Until: now.Truncate(time.Hour).Add(time.Hour)})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.Subject] = Reading{Recent: Value{N: row.Recent}, Baseline: Value{N: row.Baseline}, Peak: row.Peak}
		}
		return out, nil
	}
	from := now.Add(-r.Window)
	recent, err := s.Read(ctx, d, from, now, now)
	if err != nil {
		return nil, err
	}
	for subject, v := range recent {
		out[subject] = Reading{Recent: v}
	}
	if r.Baseline <= 0 {
		return out, nil
	}
	before, err := s.Read(ctx, d, from.Add(-r.Baseline), from, now)
	if err != nil {
		return nil, err
	}
	for subject, v := range before {
		reading := out[subject]
		reading.Baseline = v
		out[subject] = reading
	}
	return out, nil
}

func (r Rule) raise(ctx context.Context, q *gen.Queries, merchant uuid.UUID, subject string, v Reading) error {
	evidence := map[string]any{"rule": r.Name, "signal": r.Signal, "subject": subject,
		"window_minutes": int64(r.Window / time.Minute), "count": v.Recent.N}
	if v.Recent.Of > 0 {
		evidence["of"], evidence["rate"] = v.Recent.Of, rate(v.Recent)
	}
	if len(v.Recent.Codes) > 0 {
		evidence["codes"] = v.Recent.Codes
	}
	if r.Baseline > 0 {
		evidence["baseline_minutes"], evidence["baseline_count"] = int64(r.Baseline/time.Minute), v.Baseline.N
		if v.Baseline.Of > 0 {
			evidence["baseline_of"], evidence["baseline_rate"] = v.Baseline.Of, rate(v.Baseline)
		}
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: merchant, Type: r.Type, PSP: pspOf(subject), Subject: r.Name + ":" + subject,
		Severity: r.Severity, Action: r.Action(subject, v), Evidence: raw})
	return err
}

// codes names a reading's response codes, most frequent first.
func codes(v Value) string {
	keys := slices.Collect(maps.Keys(v.Codes))
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp.Compare(v.Codes[b], v.Codes[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	out := make([]string, 0, len(keys))
	for _, code := range keys {
		named := code
		if meaning, ok := codeMeanings[code]; ok {
			named += " " + meaning
		}
		out = append(out, fmt.Sprintf("%s ×%d", named, v.Codes[code]))
	}
	return strings.Join(out, ", ")
}

// rate is a share as a percentage with one decimal.
func rate(v Value) string {
	if v.Of == 0 {
		return "n/a"
	}
	tenths := (1000*v.N + v.Of/2) / v.Of
	return fmt.Sprintf("%d.%d%%", tenths/10, tenths%10)
}
