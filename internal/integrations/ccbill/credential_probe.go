package ccbill

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// probeSubscriptionID is a synthetic 18-digit placeholder CCBill subscription
// id no account holds. CCBill validates account setup and DataLink login before
// evaluating subscriptionId, answering -2, -3, or -4 to an authenticated login
// querying this synthetic nonexistent id.
const probeSubscriptionID = "100000000000000001"

// CCBill locks a DataLink login out for an hour after three failed ones
// (-12). A login, the client account and the username, is probed at most
// ProbeFailures times an hour that CCBill refuses, whichever merchant or
// money class declares it, so a probe never makes the third; a stranger's
// refused probes hold only the username they named.
const (
	ProbeInterval = time.Hour
	ProbeFailures = 2
	// ProbeTimeout bounds one probe, and the lease its in-flight slot holds:
	// a probe killed in flight frees it this soon.
	ProbeTimeout = 15 * time.Second
)

// ProbeLimitedError is a probe not sent: the login's refused probes within
// ProbeInterval reached ProbeFailures, or another probe of it is in flight.
// Until is when it may be probed, Wait how long that was from the refusal.
type ProbeLimitedError struct {
	Until time.Time
	Wait  time.Duration
}

func (e *ProbeLimitedError) Error() string {
	return fmt.Sprintf("ccbill credential probe: CCBill refused this login within the hour, or it is being probed; probe again after %s", e.Until.UTC().Format(time.RFC3339))
}

// BackoffUntil reports when the login's probe hold opens.
func (e *ProbeLimitedError) BackoffUntil() time.Time { return e.Until }

// AuthLockoutError is returned when a CCBill login's shared auth-failure
// circuit breaker is open (either tripped by this call or blocking a call
// before hitting the wire), preventing CCBill's 1-hour -12 account lockout.
// It wraps ErrDataLinkAuth and implements BackoffUntil so background readers
// pause cleanly until Until.
type AuthLockoutError struct {
	Until time.Time
	Wait  time.Duration
	Cause error
}

func (e *AuthLockoutError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s (login backoff until %s)", e.Cause.Error(), e.Until.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("%v: login backoff until %s", ErrDataLinkAuth, e.Until.UTC().Format(time.RFC3339))
}

func (e *AuthLockoutError) Unwrap() error {
	if e.Cause != nil {
		return e.Cause
	}
	return ErrDataLinkAuth
}

// BackoffUntil reports when the login's auth-failure cooldown opens.
func (e *AuthLockoutError) BackoffUntil() time.Time { return e.Until }

// CredentialsRefused marks AuthLockoutError as a credentials refusal so
// background workers record the refusal and stop instead of snoozing forever.
func (e *AuthLockoutError) CredentialsRefused() bool { return true }

// DataLinkRefusalError is an explicit CCBill DataLink authentication or access
// refusal carrying a plain-English explanation for operators. It wraps
// ErrDataLinkAuth.
type DataLinkRefusalError struct {
	Code   string
	Reason string
}

func (e *DataLinkRefusalError) Error() string {
	if e.Code == "" {
		return e.Reason
	}
	return fmt.Sprintf("%s (results=%s)", e.Reason, e.Code)
}

func (e *DataLinkRefusalError) Unwrap() error { return ErrDataLinkAuth }

// probeRefusals are the subscription-management answers that refuse the
// login (CCBill API Guide, "Success and Error Codes").
var probeRefusals = map[string]string{
	"-1":  "CCBill rejected the DataLink username or password",
	"-8":  "CCBill rejected this server's outbound IP address; add it under Valid IPs in CCBill DataLink Services Suite",
	"-9":  "this CCBill DataLink user lacks permission for Subscription Management (enable SMS - viewSubscriptionStatus in CCBill DataLink Services Suite)",
	"-10": "CCBill DataLink is not enabled for this account or subaccount",
	"-12": "CCBill temporarily locked this DataLink login after 3 failed attempts; try again in an hour",
}

// ProbeCredentials proves the DataLink login by a status read of a synthetic
// subscription id no account holds. CCBill validates account setup and login
// before evaluating subscriptionId, answering -2 (invalid subscription ID),
// -3 (no record), or -4 (another account's) only to an authenticated login,
// and -1/-8/-9/-10/-12 (or -7 on a bogus username) to one it refuses.
// Subscription management is no DataLink export, so the probe takes no hourly
// slot, and it changes nothing. UNCONFIRMED: the guide does not say that -2,
// -3, or -4 binds the login to clientAccnum; a login of another account might
// answer them. The cross-merchant ownership check (one current PSP holds an
// account) bounds what such a probe can claim.
//
// The login's probe is leased for ProbeTimeout while in flight (Pacing), one
// at a time; a definite refusal (ErrDataLinkAuth: -1, -8, -9, -10, -12, an
// HTTP 401 or 403) is counted for ProbeInterval. No answer, a 5xx, a -7 or a
// canceled probe counts nothing.
func (c *DataLinkClient) ProbeCredentials(ctx context.Context) error {
	if err := c.ValidateConfig(); err != nil {
		return err
	}
	if first, wait, locked := c.authLockout(ctx); locked {
		return &ProbeLimitedError{Until: first, Wait: wait}
	}
	slots, now, login := c.slots(), c.now(), c.probeLogin()
	lease := login + ":lease"
	if until, open := slots.Claim(ctx, lease, now, now.Add(ProbeTimeout)); !open {
		return &ProbeLimitedError{Until: until, Wait: until.Sub(now)}
	}
	defer slots.Reopen(context.WithoutCancel(ctx), lease)
	probeCtx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	err := c.authenticate(probeCtx)
	var lockout *AuthLockoutError
	if errors.As(err, &lockout) && lockout.Cause == nil {
		return &ProbeLimitedError{Until: lockout.Until, Wait: lockout.Wait}
	}
	return err
}

// probeLogin is the slot key of the client's login: its account and a digest
// of its username, which is a credential. Non-default endpoints (fixtures/tests)
// include their normalized host so separate test servers remain isolated.
func (c *DataLinkClient) probeLogin() string {
	sum := sha256.Sum256([]byte(c.Username))
	key := "ccbill:probe:" + c.ClientAccNum + ":" + hex.EncodeToString(sum[:8])
	if c.BaseURL != "" && c.BaseURL != defaultDataLinkBaseURL {
		host := c.BaseURL
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Host
		}
		key += ":" + strings.ToLower(host)
	}
	return key
}

func (c *DataLinkClient) authRefusalKeys() []string {
	login := c.probeLogin()
	keys := make([]string, ProbeFailures)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s:refused:%d", login, i)
	}
	return keys
}

// authLockout reports whether this login has exhausted its ProbeFailures
// auth-refusal budget within ProbeInterval.
func (c *DataLinkClient) authLockout(ctx context.Context) (time.Time, time.Duration, bool) {
	slots, now := c.slots(), c.now()
	held, first := 0, time.Time{}
	for _, key := range c.authRefusalKeys() {
		if until, ok := slots.Opens(ctx, key, now); ok {
			held++
			if first.IsZero() || until.Before(first) {
				first = until
			}
		}
	}
	if held == ProbeFailures {
		return first, first.Sub(now), true
	}
	return time.Time{}, 0, false
}

// recordAuthFailure records an explicit CCBill auth refusal against this
// login's shared ProbeFailures budget. When immediate is true (e.g. CCBill
// already returned -12), all remaining refusal slots are claimed at once so
// subsequent calls back off immediately.
func (c *DataLinkClient) recordAuthFailure(ctx context.Context, immediate bool) (time.Time, time.Duration, bool) {
	slots, at := c.slots(), c.now()
	record := context.WithoutCancel(ctx)
	until := at.Add(ProbeInterval)
	keys := c.authRefusalKeys()
	for _, key := range keys {
		if _, taken := slots.Claim(record, key, at, until); taken && !immediate {
			break
		}
	}
	held, first := 0, time.Time{}
	for _, key := range keys {
		if opens, ok := slots.Opens(record, key, at); ok {
			held++
			if first.IsZero() || opens.Before(first) {
				first = opens
			}
		}
	}
	if held == ProbeFailures {
		return first, first.Sub(at), true
	}
	return time.Time{}, 0, false
}

func (c *DataLinkClient) recordAndWrapAuthFailure(ctx context.Context, err error, immediate bool) error {
	if until, wait, tripped := c.recordAuthFailure(ctx, immediate); tripped {
		return &AuthLockoutError{Until: until, Wait: wait, Cause: err}
	}
	return err
}

// probeUnexpectedCodes explains documented non-auth SMS refusal codes if
// CCBill ever returns one during a credential probe.
var probeUnexpectedCodes = map[string]string{
	"-5": "invalid or missing arguments",
	"-6": "unknown subscription management action",
}

func (c *DataLinkClient) authenticate(ctx context.Context) error {
	body, err := c.postSubscriptionManagementForSubaccount(ctx, actionViewSubscriptionStatus, probeSubscriptionID, c.probeSubaccount())
	if err != nil {
		return fmt.Errorf("ccbill credential probe: %w", err)
	}
	fields, code, err := parseSubscriptionManagementBody(body)
	if err != nil {
		return fmt.Errorf("ccbill credential probe: %w", err)
	}
	if _, found := fields["subscriptionStatus"]; found {
		return nil // a record: the login authenticated
	}
	if code == "" {
		code = fields["results"]
	}
	code = strings.TrimSpace(strings.Trim(code, `"`))
	switch {
	case code == "-2" || code == "-3" || code == "-4":
		return nil
	case probeRefusals[code] != "":
		c.recordAuthFailure(ctx, code == "-12")
		return fmt.Errorf("ccbill credential probe: %w", &DataLinkRefusalError{Code: code, Reason: probeRefusals[code]})
	case code == "-7":
		return fmt.Errorf("ccbill credential probe: %w: results=-7: an internal error, or a refused login", ErrDataLinkIndeterminate)
	default:
		if reason := probeUnexpectedCodes[code]; reason != "" {
			return fmt.Errorf("ccbill credential probe: subscription management answered results=%q (%s)", code, reason)
		}
		return fmt.Errorf("ccbill credential probe: subscription management answered results=%q", code)
	}
}
