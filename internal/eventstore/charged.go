package eventstore

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/retention"
)

// A meter that an allowance with overage charge includes has its usage
// stamped once more, per price line, in the buckets of the meter's charge
// grid: the limit_usage rows keyed ChargeKey. Billing judges what is free in
// time order over them, so it knows which line each bucket's usage is on.

// ChargePrefix leads the key of a meter's charged usage in limit_usage.
const ChargePrefix = "charge:"

// ChargeRowsKept is how long a bucket of charged usage is kept after it ends
// (limit_usage's TTL, in days there).
const ChargeRowsKept = retention.ChargedUsage

// ChargeLine is the price line a meter's charged usage is on: its currency,
// pricing period, price version and matrix cell. The zero PriceID is usage
// no price took, which allowances count and nothing bills.
type ChargeLine struct {
	Currency       string
	PeriodStartsAt time.Time
	PriceID        uuid.UUID
	Cell           string
}

// Priced reports a line a price took.
func (l ChargeLine) Priced() bool { return l.PriceID != uuid.Nil }

// ChargeKey is the limit_usage key of a meter's charged usage on line:
// charge:<meter>, then for a priced line /<currency>/<period micros>/<price>/<cell>.
func ChargeKey(meter string, line ChargeLine) string {
	key := ChargePrefix + meter
	if !line.Priced() {
		return key
	}
	return key + "/" + line.Currency + "/" + strconv.FormatInt(line.PeriodStartsAt.UTC().UnixMicro(), 10) + "/" + line.PriceID.String() + "/" + line.Cell
}

// parseChargeKey is a charged usage key's meter and line.
func parseChargeKey(key string) (string, ChargeLine, bool) {
	rest, ok := strings.CutPrefix(key, ChargePrefix)
	if !ok {
		return "", ChargeLine{}, false
	}
	meter, rest, priced := strings.Cut(rest, "/")
	if !priced {
		return meter, ChargeLine{}, meter != ""
	}
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) != 4 {
		return "", ChargeLine{}, false
	}
	micros, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", ChargeLine{}, false
	}
	price, err := uuid.Parse(parts[2])
	if err != nil {
		return "", ChargeLine{}, false
	}
	return meter, ChargeLine{Currency: parts[0], PeriodStartsAt: time.UnixMicro(micros).UTC(), PriceID: price, Cell: parts[3]}, true
}

// ChargeRow is a customer's charged usage of a meter on one line in the
// bucket starting at At.
type ChargeRow struct {
	CustomerID billing.CustomerID
	Meter      string
	Line       ChargeLine
	At         time.Time
	Units      int64
}

// ChargeUsage are the customers' charged usage of meters in the buckets
// that start at or after each one's floor of the meter (a customer without
// one of a meter reads none of it), by customer, meter and time.
func (s *Store) ChargeUsage(ctx context.Context, floors map[billing.CustomerID]map[string]time.Time) ([]ChargeRow, error) {
	mid, err := s.merchant(ctx)
	if err != nil || len(floors) == 0 {
		return nil, err
	}
	customers := make([]billing.CustomerID, 0, len(floors))
	var meters []string
	for c, m := range floors {
		customers = append(customers, c)
		for meter := range m {
			if !slices.Contains(meters, meter) {
				meters = append(meters, meter)
			}
		}
	}
	if len(meters) == 0 {
		return nil, nil
	}
	slices.Sort(meters)
	slices.SortFunc(customers, func(a, b billing.CustomerID) int { return strings.Compare(a.String(), b.String()) })
	var out []ChargeRow
	for chunk := range slices.Chunk(customers, allowanceChunk) {
		// Each meter's rows from each customer's floor of it: the bound is
		// in the query, so a reader of a checkpoint reads nothing before it.
		var byMeter []string
		for _, m := range meters {
			var ids, micros []string
			for _, c := range chunk {
				if at, ok := floors[c][m]; ok {
					ids = append(ids, stringLiteral(uuid.UUID(c).String()))
					micros = append(micros, "toInt64("+strconv.FormatInt(at.UTC().UnixMicro(), 10)+")")
				}
			}
			if len(ids) == 0 {
				continue
			}
			byMeter = append(byMeter, fmt.Sprintf("((limit_key = %s OR startsWith(limit_key, %s)) AND toString(customer_id) IN (%s) AND toUnixTimestamp64Micro(window_starts_at) >= transform(toString(customer_id), [%s], [%s], toInt64(0)))",
				stringLiteral(ChargePrefix+m), stringLiteral(ChargePrefix+m+"/"), strings.Join(ids, ", "), strings.Join(ids, ", "), strings.Join(micros, ", ")))
		}
		if len(byMeter) == 0 {
			continue
		}
		who := fmt.Sprintf("merchant_id = %s AND customer_id IN (%s)", mid, customerList(chunk))
		filter := fmt.Sprintf("%s AND (%s)", who, strings.Join(byMeter, " OR "))
		rows, err := s.limitRows(ctx, who, filter)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if meter, line, ok := parseChargeKey(r.Key); ok && r.Units != 0 {
				out = append(out, ChargeRow{CustomerID: r.CustomerID, Meter: meter, Line: line, At: r.WindowStartsAt, Units: r.Units})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b ChargeRow) int {
		if c := strings.Compare(a.CustomerID.String(), b.CustomerID.String()); c != 0 {
			return c
		}
		if c := strings.Compare(a.Meter, b.Meter); c != 0 {
			return c
		}
		return a.At.Compare(b.At)
	})
	return out, nil
}
