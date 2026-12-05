package billing

import "time"

// GetAccessTenureParams asks how long a customer held each of 1 to
// MaxEntitlementChecks keys. At is a past instant; zero uses the service clock.
type GetAccessTenureParams struct {
	Entitlements []string  `form:"entitlement,comma"`
	At           time.Time `form:"at"`
}

// AccessTenure is elapsed access as of AsOf, in whole seconds per requested
// entitlement: the union of the customer's windows of the products granting
// the key now, a key added later counting from each window's start and a
// removed key counting nowhere. Overlaps count once, future time never
// counts, and revocation and expiration end their windows. A window no
// source dated counts from when OpenRails recorded it.
type AccessTenure struct {
	AsOf    time.Time        `json:"as_of"`
	Seconds map[string]int64 `json:"seconds"`
}
