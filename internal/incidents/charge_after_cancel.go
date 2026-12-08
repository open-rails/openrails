package incidents

import (
	"fmt"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ChargeAfterCancelWindow is the maximum age of a charge that still raises
// pull.charge.after_cancel as an actionable refund review. Charges older than
// 180 days are past card-network refund/dispute windows and should not page as
// critical refund incidents.
const ChargeAfterCancelWindow = 180 * 24 * time.Hour

// EffectiveCancelAt returns the cancellation instant to compare a provider
// charge against. When canceledAt predates startedAt (dirty legacy timestamp
// from before a restart), canceledAt is ignored and endedAt is used instead
// (when status is canceled and endedAt does not predate startedAt). An undated
// canceled subscription also falls back to endedAt.
func EffectiveCancelAt(canceledStatus bool, startedAt, canceledAt, endedAt *time.Time) *time.Time {
	if canceledAt != nil {
		if startedAt == nil || !canceledAt.Before(*startedAt) {
			return canceledAt
		}
		if canceledStatus && endedAt != nil && !endedAt.Before(*startedAt) {
			return endedAt
		}
		return nil
	}
	if canceledStatus && endedAt != nil {
		if startedAt == nil || !endedAt.Before(*startedAt) {
			return endedAt
		}
	}
	return nil
}

// ValidCanceledAt returns canceledAt unless it predates startedAt (dirty
// legacy timestamp from before a restart).
func ValidCanceledAt(startedAt, canceledAt *time.Time) *time.Time {
	if canceledAt == nil {
		return nil
	}
	if startedAt != nil && canceledAt.Before(*startedAt) {
		return nil
	}
	return canceledAt
}

// WithinRefundWindow reports whether a charge at chargedAt is within the
// 180-day actionable refundability window relative to now.
func WithinRefundWindow(chargedAt, now time.Time) bool {
	if now.IsZero() {
		return true
	}
	return now.Sub(chargedAt) <= ChargeAfterCancelWindow
}

// ChargeAfterCancelAction builds a plain-English operator action summary for a
// pull.charge.after_cancel incident, including amount, charge date, cancel
// date, schedule status (when known), and recommended action.
func ChargeAfterCancelAction(amount int64, currency string, chargedAt time.Time, canceledAt *time.Time, cancelType string, scheduleActive *bool) string {
	formatted := moneyutil.FormatAmount(amount, currency)
	chargedDate := chargedAt.UTC().Format("Jan 2, 2006")
	var b strings.Builder
	fmt.Fprintf(&b, "Provider charged %s on %s after cancellation", formatted, chargedDate)
	if cancelType != "" {
		fmt.Fprintf(&b, " (%s)", cancelType)
	}
	if canceledAt != nil {
		fmt.Fprintf(&b, " on %s", canceledAt.UTC().Format("Jan 2, 2006"))
	}
	b.WriteString(". Billing and access remain canceled.")
	switch {
	case scheduleActive != nil && *scheduleActive:
		b.WriteString(" Provider schedule is still active — cancel schedule and refund this charge, or dismiss if already handled.")
	case scheduleActive != nil && !*scheduleActive:
		b.WriteString(" Provider schedule is stopped. Refund this charge, or dismiss if already handled.")
	default:
		b.WriteString(" Refund this charge, or dismiss if already handled.")
	}
	return b.String()
}
