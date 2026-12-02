package contract

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

// validateProviderTermsValues refuses a version whose cadence or anchor does
// not count to its first due, or whose terms bill nothing.
func validateProviderTermsValues(p Profile, values []*string) error {
	integer := func(name string, bits int) (int64, error) {
		v := value(p, values, name)
		if v == nil {
			return 0, fmt.Errorf("provider terms lack %s", name)
		}
		return strconv.ParseInt(*v, 10, bits)
	}
	instant := func(name string) (time.Time, error) {
		v := value(p, values, name)
		if v == nil {
			return time.Time{}, fmt.Errorf("provider terms lack %s", name)
		}
		return time.Parse("2006-01-02 15:04:05.999999-07", *v)
	}
	hours, errHours := integer("cadence_hours", 32)
	months, errMonths := integer("cadence_months", 32)
	version, errVersion := integer("version", 64)
	amount, errAmount := integer("amount", 64)
	from, errFrom := instant("from_due_at")
	anchor, errAnchor := instant("anchor_at")
	source := value(p, values, "source")
	if errHours != nil || errMonths != nil || errVersion != nil || errAmount != nil || errFrom != nil || errAnchor != nil || source == nil ||
		strings.TrimSpace(*source) == "" || len(*source) > 512 || version < 1 || amount <= 0 ||
		hours < 0 || months < 0 || months > 1200 || hours%24 != 0 || (hours > 0) == (months > 0) {
		return fmt.Errorf("invalid provider terms")
	}
	if err := observed.ValidTimebase(anchor, from, int(hours), int(months)); err != nil {
		return fmt.Errorf("provider terms anchor contradicts their first due")
	}
	return nil
}
