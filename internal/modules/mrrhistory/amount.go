package mrrhistory

import (
	"encoding/json"
	"math/big"
	"regexp"
	"strconv"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// MaxMRR holds one level: 10^15 native units (a billion dollars a month), so
// sums stay in bigint below nine thousand such levels.
const MaxMRR = 1_000_000_000_000_000

// namedMonths are the hour cadences that are calendar months.
var namedMonths = map[int64]int64{720: 1, 2160: 3, 4320: 6, 8760: 12}

// Monthly is amount per cycle over a month, for one seat: a calendar-month
// cadence or a named one (720, 2160, 4320 and 8760 hours are 1, 3, 6 and 12
// months) divides by its months; a week counts 52 over 12; any other window
// scales by 730.485 hours, the average Gregorian month. Rounded once, a half
// away from zero; 0 without a cycle.
func Monthly(amount int64, months, hours *int32) int64 {
	var m, h int64
	if months != nil {
		m = int64(*months)
	}
	if hours != nil {
		h = int64(*hours)
	}
	if m <= 0 {
		m = namedMonths[h]
	}
	a := big.NewRat(amount, 1)
	switch {
	case m > 0:
		return rounded(a.Quo(a, big.NewRat(m, 1)))
	case h == 168:
		return rounded(a.Mul(a, big.NewRat(52, 12)))
	case h > 0:
		return rounded(a.Mul(a, big.NewRat(730485, h*1000)))
	}
	return 0
}

// seated is perSeat for seats (at least one), held at MaxMRR.
func seated(perSeat int64, seats int64) int64 {
	level := new(big.Int).Mul(big.NewInt(perSeat), big.NewInt(max(seats, 1)))
	if level.Cmp(big.NewInt(MaxMRR)) > 0 {
		return MaxMRR
	}
	return level.Int64()
}

// PriceMRR is what seats of p add to MRR: its amount per seat over its cycle
// (its provider's stated cycle when it mirrors one), times the seats.
func PriceMRR(p *gen.BillingPrice, seats *int32) int64 {
	months, hours := PriceCycle(p)
	return seated(Monthly(models.DerefInt64(p.Amount), months, hours), seatsOf(seats))
}

// UnitMRR is what one seat of p adds to MRR.
func UnitMRR(p *gen.BillingPrice) int64 { return PriceMRR(p, nil) }

// UnitMRRSQL is UnitMRR of the prices row p, whose cycle cy is
// PriceCycleSQL's, as a numeric.
func UnitMRRSQL(p, cy string) string {
	a := `COALESCE(` + p + `.amount, 0)::numeric`
	return `least(round(CASE WHEN ` + cy + `.months > 0 THEN ` + a + ` / ` + cy + `.months WHEN ` + cy + `.hours = 168 THEN ` + a + ` * 52 / 12
    WHEN ` + cy + `.hours > 0 THEN ` + a + ` * 730.485 / ` + cy + `.hours ELSE 0 END), 1000000000000000)`
}

// PriceCycleSQL is PriceCycle of the prices row p, for a LATERAL join: its
// months (a named hour cadence's too) and hours.
func PriceCycleSQL(p string) string {
	return `(SELECT COALESCE(NULLIF(mo.n, 0), CASE ho.n WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END) AS months, ho.n AS hours
    FROM (SELECT CASE WHEN ` + p + `.provider_snapshot ? 'provider_billing_interval_months'
            THEN substring(` + p + `.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer
            ELSE ` + p + `.billing_interval_months END AS n) mo,
         (SELECT CASE WHEN ` + p + `.provider_snapshot ? 'provider_billing_interval_hours'
            THEN substring(` + p + `.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer
            ELSE ` + p + `.billing_interval_hours END AS n) ho)`
}

// LineMRR is what a bill line that paid amount for seats of p adds: that
// amount per seat over the cycle the line states, else p's.
func LineMRR(amount int64, seats int32, months, hours *int32, p *gen.BillingPrice) int64 {
	perSeat := PerSeat(amount, int64(seats))
	if positive(months) || positive(hours) {
		months, hours = nonZero(months), nonZero(hours)
	} else {
		months, hours = PriceCycle(p)
	}
	return seated(Monthly(perSeat, months, hours), int64(seats))
}

// PerSeat is what amount for seats (at least one) is a seat, rounded once.
func PerSeat(amount, seats int64) int64 { return rounded(big.NewRat(amount, max(seats, 1))) }

// Terms are a provider-run subscription's current terms: what its provider
// charges each cycle for all its seats, a version of its provider schedule.
type Terms struct {
	Amount        int64
	Currency      string
	Months, Hours *int32
}

// termsOf is a version's terms; its unused cadence is zero.
func termsOf(amount int64, currency string, months, hours int32) Terms {
	return Terms{Amount: amount, Currency: currency, Months: nonZero(&months), Hours: nonZero(&hours)}
}

// TermsMRR is a subscription's full MRR: its provider's terms t when it has
// them, else its price's for its seats.
func TermsMRR(s *gen.BillingSubscription, p *gen.BillingPrice, t *Terms) int64 {
	return ItemTermsMRR(s.Quantity, p, t)
}

// ItemTermsMRR is one subscription item's MRR: provider terms t when
// applicable, else its price's MRR for its seats.
func ItemTermsMRR(quantity *int32, p *gen.BillingPrice, t *Terms) int64 {
	if t == nil {
		return PriceMRR(p, quantity)
	}
	seats := int32(1)
	if quantity != nil {
		seats = *quantity
	}
	return LineMRR(t.Amount, seats, t.Months, t.Hours, p)
}

// TermsCurrency is the currency of TermsMRR.
func TermsCurrency(p *gen.BillingPrice, t *Terms) string {
	if t != nil {
		return t.Currency
	}
	return models.DerefStr(p.Currency)
}

// Cadence is a cycle as one comparable value: calendar months ("3M"), the
// named hour cadences as their months, else hours ("168H"); "" without one.
func Cadence(months, hours *int32) string {
	switch {
	case positive(months):
		return strconv.Itoa(int(*months)) + "M"
	case hours != nil && namedMonths[int64(*hours)] > 0:
		return strconv.FormatInt(namedMonths[int64(*hours)], 10) + "M"
	case positive(hours):
		return strconv.Itoa(int(*hours)) + "H"
	}
	return ""
}

// PriceCadence is p's Cadence.
func PriceCadence(p *gen.BillingPrice) string { return Cadence(PriceCycle(p)) }

// TermsDiffer reports whether s's provider terms t differ from its price:
// another currency, amount for its seats or cycle.
func TermsDiffer(quantity *int32, p *gen.BillingPrice, t *Terms) bool {
	if t == nil {
		return false
	}
	want := new(big.Int).Mul(big.NewInt(models.DerefInt64(p.Amount)), big.NewInt(seatsOf(quantity)))
	return t.Currency != models.DerefStr(p.Currency) || !want.IsInt64() || t.Amount != want.Int64() ||
		Cadence(t.Months, t.Hours) != PriceCadence(p)
}

var (
	monthsPattern = regexp.MustCompile(`^[0-9]{1,4}$`)
	hoursPattern  = regexp.MustCompile(`^[0-9]{1,9}$`)
)

// PriceCycle is p's billing cycle: the interval its provider bills when its
// snapshot states one (a malformed one is none), else its own.
func PriceCycle(p *gen.BillingPrice) (months, hours *int32) {
	months, hours = p.BillingIntervalMonths, p.BillingIntervalHours
	if len(p.ProviderSnapshot) == 0 {
		return months, hours
	}
	var snap map[string]json.RawMessage
	if json.Unmarshal(p.ProviderSnapshot, &snap) != nil {
		return months, hours
	}
	if raw, ok := snap["provider_billing_interval_months"]; ok {
		months = snapshotInt(raw, monthsPattern)
	}
	if raw, ok := snap["provider_billing_interval_hours"]; ok {
		hours = snapshotInt(raw, hoursPattern)
	}
	return months, hours
}

// snapshotInt is a snapshot value's text when it is a whole number pattern
// accepts.
func snapshotInt(raw json.RawMessage, pattern *regexp.Regexp) *int32 {
	text := string(raw)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		text = s
	}
	if !pattern.MatchString(text) {
		return nil
	}
	n, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		return nil
	}
	v := int32(n)
	return &v
}

func seatsOf(q *int32) int64 {
	if q == nil {
		return 1
	}
	return max(int64(*q), 1)
}

func positive(v *int32) bool { return v != nil && *v > 0 }

func nonZero(v *int32) *int32 {
	if v == nil || *v == 0 {
		return nil
	}
	return v
}

// rounded is r to the nearest integer, a half away from zero.
func rounded(r *big.Rat) int64 {
	num, den := new(big.Int).Set(r.Num()), r.Denom()
	neg := num.Sign() < 0
	num.Abs(num)
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	if rem.Lsh(rem, 1).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(1))
	}
	if neg {
		q.Neg(q)
	}
	if !q.IsInt64() {
		if neg {
			return -MaxMRR
		}
		return MaxMRR
	}
	return q.Int64()
}
