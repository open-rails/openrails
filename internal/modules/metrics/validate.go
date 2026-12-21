package metrics

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// FieldError is one corrective validation error: machine-readable code, the
// offending param, and enough context (did-you-mean + valid list) for a client
// or LLM to self-correct in one retry.
type FieldError struct {
	Code       string   `json:"code"`
	Param      string   `json:"param"`
	Message    string   `json:"message"`
	DidYouMean string   `json:"did_you_mean,omitempty"`
	Valid      []string `json:"valid,omitempty"`
}

// ValidationError carries ALL validation errors at once (never first-error-only).
type ValidationError struct {
	Errors []FieldError `json:"errors"`
}

func (e *ValidationError) Error() string {
	msgs := make([]string, len(e.Errors))
	for i, fe := range e.Errors {
		msgs[i] = fe.Message
	}
	return strings.Join(msgs, "; ")
}

func singleError(fe FieldError) *ValidationError {
	return &ValidationError{Errors: []FieldError{fe}}
}

// Plan is a validated, compilable query.
type Plan struct {
	Measures []*Measure // requested (public) measures, in request order
	Dims     []string   // non-time group-by dims, in output order (incl. implicit currency)
	HasTime  bool
	Grain    string
	From, To time.Time
	// Window is the relative time window as asked, normalized
	// (direction and seconds, e.g. last:86400), set only for an
	// hour-based (Nh or PT...) last or next range; the cache keys by it.
	Window string
	// Zone is the merchant's accounting timezone: its midnights start days,
	// weeks, months, quarters and years.
	Zone    *time.Location
	Buckets []time.Time // bucket labels (calendar starts in Zone, as UTC instants); empty when !HasTime
	Filters map[string][]string
	Order   []OrderTerm
	Limit   int
	// Compare is the comparison window: "", previous_period or previous_year.
	Compare string
	// ImplicitCurrency: currency was added as a group-by because a money measure
	// is present without a single-currency filter.
	ImplicitCurrency bool
	// AsOf is the instant the query is answered at: a fact counts once it is
	// dated by it (a scheduled movement waits for its date), and at-risk MRR
	// from it on reads state.
	AsOf time.Time
}

// zone is the plan's calendar, UTC when none was named.
func (p *Plan) zone() *time.Location {
	if p.Zone == nil {
		return time.UTC
	}
	return p.Zone
}

// ValidateAt is ValidateIn in UTC.
func ValidateAt(q *Query, now time.Time) (*Plan, *ValidationError) {
	return ValidateIn(q, now, time.UTC)
}

// ValidateIn validates q with an explicit "now" for relative ranges, its
// calendar days in zone.
func ValidateIn(q *Query, now time.Time, zone *time.Location) (*Plan, *ValidationError) {
	var errs []FieldError
	add := func(fe FieldError) { errs = append(errs, fe) }

	measures, seenMeasure := validateMeasures(q.Measures, add)
	dims, seenDim, hasTime := validateDimensions(q.By, measures, add)
	grain, from, to, relative, buckets := validateRangeAndBuckets(q, measures, now, zone, hasTime, add)
	filters := validateFilters(q.Filters, measures, dims, add)
	limit := validateOrderAndOptions(q, seenMeasure, seenDim, add)
	dims, implicitCurrency := applyImplicitCurrency(measures, dims, seenDim, filters, add)

	plan := &Plan{
		Measures: measures, Dims: dims, HasTime: hasTime, Grain: grain,
		From: from, To: to, Window: relative, Zone: zone, Buckets: buckets, Filters: filters,
		Order: q.Order, Limit: limit, Compare: q.Compare,
		ImplicitCurrency: implicitCurrency, AsOf: now.UTC(),
	}
	if len(errs) > 0 {
		return nil, &ValidationError{Errors: errs}
	}
	return plan, nil
}

func validateMeasures(names []string, add func(FieldError)) ([]*Measure, map[string]bool) {
	if len(names) == 0 {
		add(FieldError{Code: "missing_measures", Param: "measures",
			Message: "measures is required: pick at least one measure", Valid: PublicMeasureNames()})
	}
	var measures []*Measure
	seen := map[string]bool{}
	for i, name := range names {
		m, ok := measureByName[name]
		if !ok || m.Internal {
			add(unknownMeasure(fmt.Sprintf("measures[%d]", i), name))
			continue
		}
		if seen[name] {
			add(FieldError{Code: "duplicate_measure", Param: fmt.Sprintf("measures[%d]", i),
				Message: fmt.Sprintf("measure %q requested more than once", name)})
			continue
		}
		seen[name] = true
		measures = append(measures, m)
	}
	return measures, seen
}

func validateDimensions(by []string, measures []*Measure, add func(FieldError)) ([]string, map[string]bool, bool) {
	hasTime := false
	var dims []string
	seenDim := map[string]bool{}
	for i, name := range by {
		if name == "time" {
			if hasTime {
				add(FieldError{Code: "duplicate_dimension", Param: fmt.Sprintf("by[%d]", i), Message: `"time" requested more than once`})
			}
			hasTime = true
			for _, m := range measures {
				if m.Untimed {
					add(FieldError{Code: "dimension_not_allowed", Param: fmt.Sprintf("by[%d]", i),
						Message: fmt.Sprintf("measure %q has no time series: its own dimensions order it (%s), and the range picks what it reads", m.Name, strings.Join(m.Dims, ", ")),
						Valid:   m.Dims})
				}
			}
			continue
		}
		d, ok := dimensionByName[name]
		if !ok {
			add(unknownDimension("unknown_dimension", fmt.Sprintf("by[%d]", i), name, DimensionNames()))
			continue
		}
		if seenDim[d.Name] {
			add(FieldError{Code: "duplicate_dimension", Param: fmt.Sprintf("by[%d]", i),
				Message: fmt.Sprintf("dimension %q requested more than once", name)})
			continue
		}
		seenDim[d.Name] = true
		dims = append(dims, d.Name)
	}
	for _, m := range measures {
		for _, dim := range dims {
			if !m.allowsDim(dim) {
				add(FieldError{Code: "dimension_not_allowed", Param: "by",
					Message: fmt.Sprintf("measure %q does not support dimension %q; supported: %s (plus time)", m.Name, dim, strings.Join(m.Dims, ", ")),
					Valid:   m.Dims})
			}
		}
	}
	return dims, seenDim, hasTime
}

func validateRangeAndBuckets(q *Query, measures []*Measure, now time.Time, zone *time.Location, hasTime bool, add func(FieldError)) (grain string, from, to time.Time, relative string, buckets []time.Time) {
	grain = q.Grain
	if grain == "" {
		grain = "day"
	}
	validGrain := contains(Grains, grain)
	if !validGrain {
		fe := FieldError{Code: "invalid_grain", Param: "grain",
			Message: fmt.Sprintf("unknown grain %q", q.Grain), Valid: Grains}
		if s, ok := suggest(q.Grain, Grains); ok {
			fe.DidYouMean = s
			fe.Message = fmt.Sprintf("unknown grain %q: did you mean %q?", q.Grain, s)
		}
		add(fe)
	}

	var rangeResolved bool
	from, to, relative, rangeResolved = resolveQueryRange(q.Range, now, zone, add)
	if rangeResolved {
		if readsRenewalForecast(measures) {
			year, month, day := now.In(zone).Date()
			horizon := calendarutil.DayStart(year, month+renewalForecastMonths, day, zone)
			if to.After(horizon) {
				add(FieldError{Code: "invalid_range", Param: "range",
					Message: fmt.Sprintf("renewal forecasts end within %d months of today", renewalForecastMonths)})
			}
		}
		if validateRangeYears(from, to, q.Compare, zone, add) && !hasTime {
			spanGrain := calendarutil.Day
			if readsOnlyCohorts(measures) {
				spanGrain = calendarutil.Month
			}
			starts, _ := calendarutil.Buckets(from, to, spanGrain, zone, MaxBuckets)
			if len(starts) > MaxBuckets {
				add(FieldError{Code: "range_too_many_buckets", Param: "range",
					Message: fmt.Sprintf("range exceeds %d %s buckets — shrink the range", MaxBuckets, spanGrain)})
			}
		}
	}
	if grain == "auto" && !from.IsZero() && from.Before(to) {
		grain = autoGrain(from, to)
	}
	if hasTime && validGrain && grain != "auto" && !from.IsZero() && from.Before(to) {
		buckets, _ = calendarutil.Buckets(from, to, grain, zone, MaxBuckets)
		if len(buckets) > MaxBuckets {
			add(FieldError{Code: "range_too_many_buckets", Param: "range",
				Message: fmt.Sprintf("range at grain %q yields %d buckets; max %d — shrink the range or coarsen the grain", grain, len(buckets), MaxBuckets)})
		}
	}
	return grain, from, to, relative, buckets
}

func resolveQueryRange(rg *QueryRange, now time.Time, zone *time.Location, add func(FieldError)) (from, to time.Time, relative string, resolved bool) {
	if rg == nil || (rg.Last == "" && rg.Next == "" && (rg.From == "" || rg.To == "")) {
		add(FieldError{Code: "missing_range", Param: "range",
			Message: `range is required: {"from":"YYYY-MM-DD","to":"YYYY-MM-DD"} (dates are inclusive days in the accounting timezone), RFC3339 timestamps [from,to), or a relative window {"last":"7d"} / {"last":"P7D"} (Nh or PT… ending now; Nd|Nw|Nm|Ny or P…D|W|M|Y ending today) or {"next":"12w"} / {"next":"P12W"} (starting today)`})
		return time.Time{}, time.Time{}, "", false
	}
	if rg.Last != "" || rg.Next != "" {
		return resolveRelativeQueryRange(rg, now, zone, add)
	}
	var okFrom, okTo bool
	from, okFrom = parseRangeTime(rg.From, false, zone)
	to, okTo = parseRangeTime(rg.To, true, zone)
	if !okFrom {
		add(FieldError{Code: "invalid_range", Param: "range.from",
			Message: fmt.Sprintf("could not parse %q: use YYYY-MM-DD or RFC3339", rg.From)})
	}
	if !okTo {
		add(FieldError{Code: "invalid_range", Param: "range.to",
			Message: fmt.Sprintf("could not parse %q: use YYYY-MM-DD or RFC3339", rg.To)})
	}
	if okFrom && okTo && !from.Before(to) {
		add(FieldError{Code: "invalid_range", Param: "range",
			Message: fmt.Sprintf("range.from (%s) must be before range.to (%s)", rg.From, rg.To)})
	}
	return from, to, "", okFrom && okTo && from.Before(to)
}

func resolveRelativeQueryRange(rg *QueryRange, now time.Time, zone *time.Location, add func(FieldError)) (from, to time.Time, relative string, resolved bool) {
	if rg.From != "" || rg.To != "" || (rg.Last != "" && rg.Next != "") {
		add(FieldError{Code: "invalid_range", Param: "range",
			Message: `range.last, range.next and range.from/range.to are mutually exclusive: use one relative window or explicit dates`})
		return time.Time{}, time.Time{}, "", false
	}
	param, window, direction := "range.last", rg.Last, "last"
	var ok bool
	if rg.Next != "" {
		param, window, direction = "range.next", rg.Next, "next"
		from, to, ok = resolveNext(window, now, zone)
	} else {
		from, to, ok = resolveLast(window, now, zone)
	}
	if !ok {
		add(FieldError{Code: "invalid_range", Param: param,
			Message: fmt.Sprintf(`could not parse %q: use "<N>h", "<N>d", "<N>w", "<N>m", "<N>y" or an ISO 8601 duration such as "PT24H", "P7D", "P1W", "P1M", "P1Y" (e.g. "7d"/"P7D" = the past 7 days incl. today; as next, today and the 6 days after)`, window)})
		return from, to, "", false
	}
	if unit, _, seconds, _ := parseRelativeWindow(window); unit == "s" {
		relative = direction + ":" + strconv.FormatInt(seconds, 10)
	}
	return from, to, relative, true
}

func validateRangeYears(from, to time.Time, compare string, zone *time.Location, add func(FieldError)) bool {
	earliest := from
	switch compare {
	case "previous_year":
		earliest = yearBefore(from, zone)
	case "previous_period":
		earliest = from.Add(-to.Sub(from))
	}
	for _, at := range []time.Time{from, to, earliest} {
		if year := at.UTC().Year(); year < 1 || year > 9999 {
			add(FieldError{Code: "invalid_range", Param: "range", Message: "range must fall within years 1 to 9999"})
			return false
		}
	}
	return true
}

func validateFilters(raw map[string][]string, measures []*Measure, dims []string, add func(FieldError)) map[string][]string {
	filters := map[string][]string{}
	filterDims := make([]string, 0, len(raw))
	for name := range raw {
		filterDims = append(filterDims, name)
	}
	sort.Strings(filterDims)
	for _, name := range filterDims {
		vals := raw[name]
		d, ok := dimensionByName[name]
		if !ok || name == "time" {
			add(unknownDimension("unknown_filter_dimension", "filters."+name, name, filterableDimNames()))
			continue
		}
		if len(vals) == 0 {
			add(FieldError{Code: "invalid_filter_value", Param: "filters." + name,
				Message: fmt.Sprintf("filter %q needs at least one value", name)})
			continue
		}
		validateFilterValues(name, vals, measures, add)
		if d.Parse != nil {
			vals = parseFilterValues(name, vals, d.Parse, add)
		}
		// Filters must be honored by every requested measure (a silently ignored
		// filter is worse than a 400).
		for _, m := range measures {
			if !m.allowsDim(name) {
				add(FieldError{Code: "dimension_not_allowed", Param: "filters." + name,
					Message: fmt.Sprintf("measure %q cannot be filtered by %q; supported: %s", m.Name, name, strings.Join(m.Dims, ", ")),
					Valid:   m.Dims})
			}
		}
		if name == "currency" {
			// Stored currency is upper case, so "usd" must still match;
			// normalizing here keeps the SQL comparison index-friendly.
			normalized := make([]string, 0, len(vals))
			for _, v := range vals {
				normalized = append(normalized, ledger.NormalizeCurrency(v))
			}
			vals = normalized
		}
		filters[name] = vals
	}
	for _, m := range measures {
		if m.Per != "" && !contains(dims, m.Per) && len(filters[m.Per]) != 1 {
			add(FieldError{Code: "dimension_required", Param: "by",
				Message: fmt.Sprintf("measure %q adds unlike things across %s: group by %q or filter it to one value", m.Name, m.Per, m.Per),
				Valid:   m.values[m.Per]})
		}
	}
	return filters
}

func validateFilterValues(name string, vals []string, measures []*Measure, add func(FieldError)) {
	// A dimension's vocabulary may depend on the measure (outcome).
	refused := map[string]bool{}
	for _, m := range measures {
		valid := m.valuesOf(name)
		if valid == nil {
			continue
		}
		for _, v := range vals {
			if contains(valid, v) || refused[v] {
				continue
			}
			refused[v] = true
			fe := FieldError{Code: "invalid_filter_value", Param: "filters." + name,
				Message: fmt.Sprintf("invalid value %q for %q on %q", v, name, m.Name), Valid: valid}
			if s, ok := suggest(v, valid); ok {
				fe.DidYouMean = s
				fe.Message = fmt.Sprintf("invalid value %q for %q on %q: did you mean %q?", v, name, m.Name, s)
			}
			add(fe)
		}
	}
}

func parseFilterValues(name string, vals []string, parse func(string) (string, error), add func(FieldError)) []string {
	parsed := make([]string, 0, len(vals))
	for _, v := range vals {
		canonical, err := parse(v)
		if err != nil {
			add(FieldError{Code: "invalid_filter_value", Param: "filters." + name,
				Message: fmt.Sprintf("invalid value %q for %q: %v", v, name, err)})
			continue
		}
		parsed = append(parsed, canonical)
	}
	return parsed
}

func validateOrderAndOptions(q *Query, seenMeasure, seenDim map[string]bool, add func(FieldError)) int {
	for i, o := range q.Order {
		if (o.Measure == "") == (o.Dimension == "") {
			add(FieldError{Code: "invalid_order", Param: fmt.Sprintf("order[%d]", i),
				Message: `each order term needs exactly one of "measure" or "dimension"`})
			continue
		}
		if o.Dir != "" && o.Dir != "asc" && o.Dir != "desc" {
			add(FieldError{Code: "invalid_order", Param: fmt.Sprintf("order[%d].dir", i),
				Message: fmt.Sprintf("invalid dir %q", o.Dir), Valid: []string{"asc", "desc"}})
		}
		if o.Measure != "" && !seenMeasure[o.Measure] {
			add(FieldError{Code: "invalid_order", Param: fmt.Sprintf("order[%d].measure", i),
				Message: fmt.Sprintf("order measure %q is not in measures", o.Measure), Valid: q.Measures})
		}
		if o.Dimension != "" && o.Dimension != "time" && !seenDim[o.Dimension] {
			add(FieldError{Code: "invalid_order", Param: fmt.Sprintf("order[%d].dimension", i),
				Message: fmt.Sprintf("order dimension %q is not in by", o.Dimension), Valid: q.By})
		}
	}
	limit := DefaultLimit
	if q.Limit != nil {
		limit = *q.Limit
		if limit < 1 || limit > MaxLimit {
			add(FieldError{Code: "invalid_limit", Param: "limit",
				Message: fmt.Sprintf("limit %d out of range [1, %d]", limit, MaxLimit)})
		}
	}
	if q.Compare != "" && !contains(Compares, q.Compare) {
		fe := FieldError{Code: "invalid_compare", Param: "compare",
			Message: fmt.Sprintf("unknown compare %q", q.Compare), Valid: Compares}
		if s, ok := suggest(q.Compare, fe.Valid); ok {
			fe.DidYouMean = s
			fe.Message = fmt.Sprintf("unknown compare %q: did you mean %q?", q.Compare, s)
		}
		add(fe)
	}
	return limit
}

func applyImplicitCurrency(measures []*Measure, dims []string, seenDim map[string]bool, filters map[string][]string, add func(FieldError)) ([]string, bool) {
	moneyPresent := false
	for _, m := range measures {
		if m.Money {
			moneyPresent = true
			break
		}
	}
	if !moneyPresent || seenDim["currency"] || len(filters["currency"]) == 1 {
		return dims, false
	}
	dims = append(dims, "currency")
	// Every money measure supports currency by construction; non-money
	// measures in the same query must tolerate the implicit grouping too.
	for _, m := range measures {
		if !m.allowsDim("currency") {
			add(FieldError{Code: "dimension_not_allowed", Param: "measures",
				Message: fmt.Sprintf("query mixes money measures (implicit currency group-by) with %q, which does not support the currency dimension; filter to one currency or drop one side", m.Name),
				Valid:   m.Dims})
		}
	}
	return dims, true
}

var lastRangeRe = regexp.MustCompile(`^([0-9]+)([hdwmy])$`)

// maxWindow is the hours in 10,000 years: a window of more units leaves
// years 1-9999 in any unit, and clamping to it keeps the arithmetic from
// wrapping back into them.
const maxWindow = 10_000 * 366 * 24

// parseRelativeWindow parses a relative window in legacy form ("24h", "7d",
// "12w", "6m", "1y") or strict ISO 8601 duration form ("PT24H", "PT15M",
// "PT30S", "P7D", "P12W", "P6M", "P1Y", "P1Y6M"). Time-only durations return
// unit "s" with exact seconds; date/calendar durations return "d", "w", "m",
// or "y" with count n. Mixing date and time parts is refused because date
// windows align to midnight in the merchant's timezone while time windows
// offset directly from now.
func parseRelativeWindow(input string) (unit string, n int, seconds int64, ok bool) {
	if m := lastRangeRe.FindStringSubmatch(input); m != nil {
		v, err := strconv.Atoi(m[1])
		if err != nil || v < 1 {
			return "", 0, 0, false
		}
		v = min(v, maxWindow)
		if m[2] == "h" {
			return "s", 0, int64(v) * 3600, true
		}
		return m[2], v, 0, true
	}
	if !strings.HasPrefix(input, "P") {
		return "", 0, 0, false
	}
	d, err := syntax.ParseISO8601Duration(input)
	if err != nil || (d.HasDate && d.HasTime) {
		return "", 0, 0, false
	}
	switch {
	case d.Years > 0 && d.Months == 0:
		return "y", int(min(d.Years, int64(maxWindow))), 0, true
	case d.Years > 0 || d.Months > 0:
		var months int64
		if d.Years > int64(maxWindow)/12 {
			months = int64(maxWindow)
		} else {
			months = min(d.Years*12+min(d.Months, int64(maxWindow)), int64(maxWindow))
		}
		return "m", int(months), 0, true
	case d.Weeks > 0:
		return "w", int(min(d.Weeks, int64(maxWindow))), 0, true
	case d.Days > 0:
		return "d", int(min(d.Days, int64(maxWindow))), 0, true
	default:
		const maxSeconds = int64(maxWindow) * 3600
		var total int64
		addClamped := func(v, factor int64) {
			if v <= 0 {
				return
			}
			if v >= (maxSeconds-total)/factor {
				total = maxSeconds
				return
			}
			total += v * factor
		}
		addClamped(d.Hours, 3600)
		addClamped(d.Minutes, 60)
		addClamped(d.Seconds, 1)
		return "s", 0, total, true
	}
}

// resolveLast turns a relative window ("24h"/"PT24H", "PT15M", "7d"/"P7D",
// "12w"/"P12W", "6m"/"P6M", "1y"/"P1Y") into a range ending now: time windows
// the instants before now, any other an inclusive day range in zone ending
// today: "7d"/"P7D" = the past 7 calendar days including today. Day bounds
// match date-form from/to semantics (from = day start, to = day end
// exclusive), as UTC instants.
func resolveLast(last string, now time.Time, zone *time.Location) (from, to time.Time, ok bool) {
	unit, n, seconds, ok := parseRelativeWindow(last)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if unit == "s" {
		// Days, then sub-day remainder: a time.Duration of many hours overflows.
		days := int(seconds / 86400)
		rem := time.Duration(seconds%86400) * time.Second
		return now.UTC().AddDate(0, 0, -days).Add(-rem), now.UTC(), true
	}
	// Dates, not wall clocks: a day that starts at a transition stays whole.
	y, mo, d := now.In(zone).Date()
	d++ // inclusive of today
	to = calendarutil.DayStart(y, mo, d, zone)
	switch unit {
	case "d":
		from = calendarutil.DayStart(y, mo, d-n, zone)
	case "w":
		from = calendarutil.DayStart(y, mo, d-7*n, zone)
	case "m":
		from = calendarutil.DayStart(y, mo-time.Month(n), d, zone)
	case "y":
		from = calendarutil.DayStart(y-n, mo, d, zone)
	}
	return from.UTC(), to.UTC(), true
}

// resolveNext is resolveLast forward: a time window from now, or N days, weeks,
// months or years from the start of today in zone.
func resolveNext(next string, now time.Time, zone *time.Location) (from, to time.Time, ok bool) {
	unit, n, seconds, ok := parseRelativeWindow(next)
	if !ok {
		return time.Time{}, time.Time{}, false
	}
	if unit == "s" {
		days := int(seconds / 86400)
		rem := time.Duration(seconds%86400) * time.Second
		return now.UTC(), now.UTC().AddDate(0, 0, days).Add(rem), true
	}
	y, mo, d := now.In(zone).Date()
	from = calendarutil.DayStart(y, mo, d, zone)
	switch unit {
	case "d":
		to = calendarutil.DayStart(y, mo, d+n, zone)
	case "w":
		to = calendarutil.DayStart(y, mo, d+7*n, zone)
	case "m":
		to = calendarutil.DayStart(y, mo+time.Month(n), d, zone)
	case "y":
		to = calendarutil.DayStart(y+n, mo, d, zone)
	}
	return from.UTC(), to.UTC(), true
}

// autoGrain is the grain a range reads best at: days up to 45, weeks up to
// 26, then months.
func autoGrain(from, to time.Time) string {
	switch days := to.Sub(from).Hours() / 24; {
	case days <= 45:
		return "day"
	case days <= 26*7:
		return "week"
	}
	return "month"
}

// unknownMeasure refuses a name the registry does not serve: a planned one
// says so, any other gets a did-you-mean.
func unknownMeasure(param, name string) FieldError {
	fe := FieldError{Code: "unknown_measure", Param: param, Valid: PublicMeasureNames()}
	if contains(Deferred, name) {
		fe.Message = fmt.Sprintf("measure %q is planned and not available yet", name)
		return fe
	}
	fe.Message = fmt.Sprintf("unknown measure %q", name)
	if s, ok := suggest(name, fe.Valid); ok {
		fe.DidYouMean = s
		fe.Message = fmt.Sprintf("unknown measure %q: did you mean %q?", name, s)
	}
	return fe
}

// unknownDimension refuses a dimension no measure has.
func unknownDimension(code, param, name string, valid []string) FieldError {
	fe := FieldError{Code: code, Param: param, Valid: valid}
	fe.Message = fmt.Sprintf("unknown dimension %q", name)
	if code == "unknown_filter_dimension" {
		fe.Message = fmt.Sprintf("unknown filter dimension %q (time is filtered via range)", name)
	}
	if s, ok := suggest(name, valid); ok {
		fe.DidYouMean = s
		fe.Message += fmt.Sprintf(": did you mean %q?", s)
	}
	return fe
}

func filterableDimNames() []string {
	out := make([]string, 0, len(Dimensions))
	for i := range Dimensions {
		if Dimensions[i].Name != "time" {
			out = append(out, Dimensions[i].Name)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ReadsUsage reports whether the plan needs the event store.
func (p *Plan) ReadsUsage() bool {
	for _, m := range p.Measures {
		for _, leaf := range m.components() {
			if storeFamily(leaf.Family) || leaf.Family == FamDepletion {
				return true
			}
		}
	}
	return false
}

const renewalForecastMonths = 12

func readsRenewalForecast(measures []*Measure) bool {
	for _, m := range measures {
		for _, leaf := range m.components() {
			if leaf.Family == FamRenewalsDue || leaf.Family == FamForecast {
				return true
			}
		}
	}
	return false
}

// ReadsOps reports whether the plan requests any operator-only (GroupOps)
// measure.
func (p *Plan) ReadsOps() bool {
	for _, m := range p.Measures {
		if m.Group == GroupOps {
			return true
		}
	}
	return false
}
