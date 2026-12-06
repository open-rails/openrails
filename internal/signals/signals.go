// Package signals is what OpenRails measures and when a measure is a
// problem. A signal is counted (occurrences nothing else stores, summed in
// memory and added hourly to signal_counts) or derived (a read of facts
// already kept). A rule names a signal, a window and one condition, and
// raises its incident while the condition holds and resolves it once it no
// longer does.
package signals

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
)

// Audience is whose a signal is: a merchant's, counted under the merchant on
// its context, or the deployment's.
type Audience string

const (
	Merchant   Audience = "merchant"
	Deployment Audience = "deployment"
)

// Signal is one measure.
type Signal struct {
	Name     string
	Audience Audience
	// Subject is what it is about: SubjectSource, SubjectPSP, SubjectPSPOwner
	// or SubjectRail.
	Subject string
	// Read is a derived signal's reading over [from, to) for the merchant on
	// ctx, by subject; nil for a counted one.
	Read func(ctx context.Context, d *db.DB, from, to, now time.Time) (map[string]Value, error)
}

// Value is a reading: N occurrences and, of a share, the volume Of they are
// out of; Codes counts them by the provider's response code where it names
// what to fix.
type Value struct {
	N, Of int64
	Codes map[string]int64
}

// Subject kinds.
const (
	// SubjectSource: a webhook's source, its PSP (psp_…) or its card vault
	// (custodian:…).
	SubjectSource = "source"
	// SubjectPSP: a PSP (psp_…).
	SubjectPSP = "psp"
	// SubjectPSPOwner: a PSP and who ran the attempt (psp_…:engine).
	SubjectPSPOwner = "psp_owner"
	// SubjectRail: a rail (nmi, stripe, …).
	SubjectRail = "rail"
	// SubjectPortalFailure: a client portal failure tuple (<surface>:<driver>:<reason>).
	SubjectPortalFailure = "portal_failure"
)

// The signals.
const (
	// WebhookAccepted: a verified delivery from a source.
	WebhookAccepted = "webhook.accepted"
	// WebhookRejected: a delivery to a source that failed its verification.
	WebhookRejected = "webhook.rejected"
	// WebhookUnresolved: a delivery naming no account OpenRails knows.
	WebhookUnresolved = "webhook.unresolved"
	// WebhookDrift: a change a PSP read applied while no webhook had arrived
	// since the read before: one a webhook should have announced.
	WebhookDrift = "webhook.drift"

	// NewCardDeclines: customer-present new-card attempts declined or refused,
	// of those answered.
	NewCardDeclines = "payments.new_card_declines"
	// RebillFailures: renewals whose first attempt failed, of those tried.
	RebillFailures = "payments.rebill_failures"
	// SystemErrors: attempts refused on our side or our processor's, of all.
	SystemErrors = "payments.system_errors"
	// CredentialRefusals: NMI answers that our account or credentials are
	// refused (410, 411).
	CredentialRefusals = "payments.credential_refusals"
	// RenewalRefusals: engine renewals NMI refused for our account or request.
	RenewalRefusals = "payments.renewal_refusals"

	// SignalPortalClientFailure: a browser-side payment portal failure reported
	// by billing-ui or the hosted payment page.
	SignalPortalClientFailure = "portal.client_failure"
)

var registry = []Signal{
	{Name: WebhookAccepted, Audience: Merchant, Subject: SubjectSource},
	{Name: WebhookRejected, Audience: Merchant, Subject: SubjectSource},
	{Name: WebhookUnresolved, Audience: Deployment, Subject: SubjectRail},
	{Name: WebhookDrift, Audience: Merchant, Subject: SubjectPSP},
	{Name: NewCardDeclines, Audience: Merchant, Subject: SubjectPSPOwner, Read: newCardDeclines},
	{Name: RebillFailures, Audience: Merchant, Subject: SubjectPSPOwner, Read: rebillFailures},
	{Name: SystemErrors, Audience: Merchant, Subject: SubjectPSPOwner, Read: systemErrors},
	{Name: CredentialRefusals, Audience: Merchant, Subject: SubjectPSPOwner, Read: credentialRefusals},
	{Name: RenewalRefusals, Audience: Merchant, Subject: SubjectPSPOwner, Read: renewalRefusals},
	{Name: SignalPortalClientFailure, Audience: Merchant, Subject: SubjectPortalFailure},
}

var byName = func() map[string]Signal {
	m := make(map[string]Signal, len(registry))
	for _, s := range registry {
		if _, dup := m[s.Name]; dup {
			panic("signals: " + s.Name + " registered twice")
		}
		m[s.Name] = s
	}
	return m
}()

// Lookup is the registered signal of name.
func Lookup(name string) (Signal, bool) {
	s, ok := byName[name]
	return s, ok
}

// Signals lists every registered signal.
func Signals() []Signal { return slices.Clone(registry) }

// Counted reports a signal signals.Count records.
func (s Signal) Counted() bool { return s.Read == nil }

// PSP is the subject of a PSP's signal.
func PSP(id uuid.UUID) string { return billing.PSPID(id).String() }

// Custodian is the subject of a card vault's signal.
func Custodian(id uuid.UUID) string { return "custodian:" + id.String() }

// pspOf is the PSP a subject names first, if any.
func pspOf(subject string) *uuid.UUID {
	head, _, _ := strings.Cut(subject, ":")
	id, err := billing.ParsePSPID(head)
	if err != nil {
		return nil
	}
	u := id.UUID()
	return &u
}

func init() {
	for _, r := range rules {
		s, ok := byName[r.Signal]
		switch {
		case !ok:
			panic(fmt.Sprintf("signals: rule %s reads unknown signal %s", r.Name, r.Signal))
		case s.Audience != Merchant:
			panic(fmt.Sprintf("signals: rule %s reads the deployment's %s; rules evaluate merchants", r.Name, r.Signal))
		}
		if err := r.valid(); err != nil {
			panic(fmt.Sprintf("signals: rule %s: %v", r.Name, err))
		}
	}
}
