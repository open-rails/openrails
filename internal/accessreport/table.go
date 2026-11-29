package accessreport

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// WriteTable prints a report as an operator reads it: its PSPs, totals, then
// each verdict's subscriptions with what OpenRails records, what the provider
// says, why, and the change its proposal would make.
func WriteTable(w io.Writer, r billing.AccessReport, lines []billing.AccessReportLine) error {
	fmt.Fprintf(w, "Access report %s, started %s by %s", r.Status, stamp(&r.StartedAt), r.RequestedBy)
	if r.CompletedAt != nil {
		fmt.Fprintf(w, ", finished %s", stamp(r.CompletedAt))
	}
	fmt.Fprintf(w, ": %d subscriptions holding access.\n", r.Lines)
	if r.Failure != nil {
		fmt.Fprintf(w, "Failed: %s\n", *r.Failure)
	}
	fmt.Fprintln(w, "It changed nothing: approve or deny its proposals in the console's Ops > Pending actions, or with `openrails proposals approve|dismiss`.")

	fmt.Fprintln(w, "\nPSPS")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "PSP\tRAIL\tSUBSCRIPTIONS\tREAD")
	for _, p := range r.PSPs {
		read := "read"
		if p.Unread != nil {
			read = *p.Unread
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\n", p.PSPID, p.Rail, p.Subscriptions, read)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	t := r.Totals
	fmt.Fprintln(w, "\nTOTALS")
	tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "VERDICT\tSUBSCRIPTIONS\tMRR")
	for _, v := range t.Verdicts {
		fmt.Fprintf(tw, "%s\t%d\t%s\n", v.Verdict, v.Count, amounts(v.MRR))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "Confirmed MRR %s; unconfirmed MRR %s.\n", amounts(t.ConfirmedMRR), amounts(t.UnconfirmedMRR))
	fmt.Fprintf(w, "Approving every proposal would end %d subscriptions and shorten the access of %d; %d would lose access at once.\n", t.Ends, t.Shortened, t.AccessLostNow)

	for _, verdict := range billing.AccessVerdicts() {
		var of []billing.AccessReportLine
		for _, l := range lines {
			if l.Verdict == verdict {
				of = append(of, l)
			}
		}
		if len(of) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s (%d)\n", strings.ToUpper(strings.ReplaceAll(string(verdict), "_", " ")), len(of))
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "SUBSCRIPTION\tCUSTOMER\tRAIL\tRECORDED\tACCESS THROUGH\tCLAIM\tPROVIDER\tOBJECT\tNEXT CHARGE\tPAID THROUGH\tREAD AT\tWHY\tCHANGE\tPROPOSAL")
		for _, l := range of {
			change := ""
			if l.Change != nil {
				change = string(*l.Change) + " to " + day(l.AccessEndsAt)
			}
			proposal := ""
			if l.Proposal != nil {
				proposal = l.Proposal.String()
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s/%s\t%s\t%s\t%s %s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.SubscriptionID, l.CustomerID, l.Rail,
				l.Recorded.Status, l.Recorded.Source, day(l.Recorded.AccessThrough), day(l.Recorded.PaidThroughClaim),
				l.Provider.Source, l.Provider.Status, text(l.Provider.ObjectID), day(l.Provider.NextChargeAt), day(l.Provider.PaidThrough), stamp(l.Provider.ReadAt),
				l.Reason, change, proposal)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}

func amounts(list []billing.AccessAmount) string {
	if len(list) == 0 {
		return "0"
	}
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = moneyutil.FormatAmount(a.Amount, string(a.Currency))
	}
	return strings.Join(out, ", ")
}

func day(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.DateOnly)
}

func stamp(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04")
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
