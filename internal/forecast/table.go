package forecast

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// WriteTable prints f as the operator reads it: its controls, each category's
// items, then the totals.
func WriteTable(w io.Writer, f billing.Forecast) error {
	c := f.Controls
	rebills, armed := "released", "armed"
	if c.RebillsHeld {
		rebills = "held"
	}
	if !c.DestructiveArmed {
		armed = "disarmed"
	}
	fmt.Fprintf(w, "Forecast at %s. Now: writes %s, rebills %s, destructive %s", f.At.UTC().Format(time.RFC3339), c.Writes, rebills, armed)
	if !c.BookArmed {
		fmt.Fprint(w, ", and this database is a copy of the billing book (it writes nothing until `openrails book arm`)")
	}
	fmt.Fprintln(w, ".\nAssumed: writes full, rebills released, destructive armed. HELD is what would still stop an item; BLOCKERS are the controls that hold it now.")
	for _, category := range billing.ForecastCategories() {
		var items []billing.ForecastItem
		for _, it := range f.Items {
			if it.Category == category {
				items = append(items, it)
			}
		}
		if len(items) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s (%d)\n", strings.ToUpper(strings.ReplaceAll(string(category), "_", " ")), len(items))
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "AT\tKIND\tCUSTOMER\tSUBSCRIPTION\tAMOUNT\tCARD\tPSP\tREASON\tHELD\tBLOCKERS")
		for _, it := range items {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", it.At.UTC().Format("2006-01-02 15:04"), it.Kind,
				str(it.CustomerID), str(it.SubscriptionID), amount(it.Amount, it.Currency), card(it.PaymentMethod), str(it.PSPID),
				it.Reason, deref(it.Held), blockers(it.Blockers))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	fmt.Fprintln(w, "\nTOTALS (what would happen)")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "CATEGORY\tCOUNT\tAMOUNT")
	for _, t := range f.Totals {
		fmt.Fprintf(tw, "%s\t%d\t%s\n", t.Category, t.Count, amount(t.Amount, t.Currency))
	}
	return tw.Flush()
}

func str[T fmt.Stringer](v *T) string {
	if v == nil {
		return ""
	}
	return (*v).String()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func amount[C ~string](a *catalog.Decimal, c *C) string {
	if a == nil || c == nil {
		return ""
	}
	if cur, ok := moneyutil.LookupCurrency(string(*c)); ok {
		return moneyutil.FormatDecimalDisplay(*a, cur)
	}
	return string(*a) + " " + string(*c)
}

func card(m *billing.ForecastPaymentMethod) string {
	switch {
	case m == nil:
		return ""
	case m.Wallet != nil:
		return *m.Wallet
	case m.Brand != nil && m.Last4 != nil:
		return *m.Brand + " " + *m.Last4
	case m.ID != nil:
		return m.ID.String()
	}
	return ""
}

func blockers(b []billing.PendingActionBlocker) string {
	out := make([]string, len(b))
	for i, x := range b {
		out[i] = string(x)
	}
	return strings.Join(out, ",")
}
