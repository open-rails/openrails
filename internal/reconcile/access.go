package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// An access report reads the provider of each subscription holding access
// with the reads the verifier makes, and concludes what the provider says
// against what OpenRails records, the provider winning for what it records.
// It writes nothing: what it would change is a proposal a person approves.

// FindingPaidThroughUncovered: a subscription holds access its provider's
// record does not cover; approving moves its paid-through (an ended one's
// end) to what the provider records, and access beyond it ends.
const FindingPaidThroughUncovered FindingType = "pull.subscription.paid_through"

// AccessSubject is one subscription an access report reads, with what
// OpenRails records beside it.
type AccessSubject struct {
	Sub                *models.Subscription
	Imported           bool
	ClaimedPaidThrough *time.Time
	ClaimedEndAt       *time.Time
	MRR                *int64
	Currency           string
	LastCharge         *billing.AccessCharge
	ChargeOnChain      bool
	// SolanaPull is the period start of the last pull its program authorized
	// and the chain settled, by SolanaSignature.
	SolanaPull      *time.Time
	SolanaSignature string
	hours, months   int
}

// AccessLine is what a report concludes of one subject, and the proposal it
// raises for the change a person would approve.
type AccessLine struct {
	Subject      *AccessSubject
	Verdict      billing.AccessVerdict
	Reason       string
	Recorded     billing.AccessRecorded
	Provider     billing.AccessProvider
	Change       *billing.AccessChange
	AccessEndsAt *time.Time
	Proposal     *Finding

	snap  *RemoteSnapshot
	bound *time.Time
	// from is the bound's paying charge, nil when unknown.
	from *time.Time
	ends bool
}

// LoadAccessSubjects loads one page of a report's subscriptions with what
// OpenRails records beside each.
func LoadAccessSubjects(ctx context.Context, d *db.DB, mid uuid.UUID, rows []gen.ListAccessReportSubjectsRow) ([]*AccessSubject, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	q := d.Gen(ctx)
	repo := subscriptions.NewSubscriptionRepo(d)
	ids := make([]uuid.UUID, 0, len(rows))
	byID := make(map[uuid.UUID]*AccessSubject, len(rows))
	out := make([]*AccessSubject, 0, len(rows))
	for _, r := range rows {
		sub, err := repo.GetByID(ctx, r.ID)
		if err != nil {
			return nil, fmt.Errorf("access report: load %s: %w", r.ID, err)
		}
		s := &AccessSubject{Sub: sub, Imported: r.FactsAuthority == string(HostFacts)}
		if s.hours, s.months, err = cycleOf(ctx, d, sub); err != nil {
			return nil, err
		}
		ids = append(ids, r.ID)
		byID[r.ID] = s
		out = append(out, s)
	}
	claims, err := q.ListPaidThroughClaims(ctx, gen.ListPaidThroughClaimsParams{MerchantID: mid, SubscriptionIds: ids})
	if err != nil {
		return nil, err
	}
	for _, c := range claims {
		at := c.PaidThrough.UTC()
		byID[c.SubscriptionID].ClaimedPaidThrough = &at
	}
	ends, err := q.ListAccessEndClaims(ctx, gen.ListAccessEndClaimsParams{MerchantID: mid, SubscriptionIds: ids})
	if err != nil {
		return nil, err
	}
	for _, e := range ends {
		at := e.EndedAt.UTC()
		byID[e.SubscriptionID].ClaimedEndAt = &at
	}
	mrr, err := q.ListAccessMRR(ctx, gen.ListAccessMRRParams{MerchantID: mid, SubscriptionIds: ids})
	if err != nil {
		return nil, err
	}
	for _, m := range mrr {
		amount := m.Mrr
		byID[m.SubscriptionID].MRR, byID[m.SubscriptionID].Currency = &amount, m.Currency
	}
	charges, err := q.ListLatestSubscriptionCharges(ctx, gen.ListLatestSubscriptionChargesParams{MerchantID: mid, SubscriptionIds: ids})
	if err != nil {
		return nil, err
	}
	for _, c := range charges {
		amount, currency := c.Amount, catalog.Currency(c.Currency)
		s := byID[c.SubscriptionID]
		s.LastCharge = &billing.AccessCharge{TransactionID: c.TransactionID, At: c.PurchasedAt.UTC(), Amount: &amount, Currency: &currency}
		s.ChargeOnChain = c.OnChain
	}
	pulls, err := q.ListSolanaPulls(ctx, gen.ListSolanaPullsParams{MerchantID: mid, SubscriptionIds: ids})
	if err != nil {
		return nil, err
	}
	for _, p := range pulls {
		at := p.PulledAt.UTC()
		byID[p.SubscriptionID].SolanaPull, byID[p.SubscriptionID].SolanaSignature = &at, p.Signature
	}
	return out, nil
}

// AccessReader reads one PSP for a report: its armed clients, or why none
// of its subscriptions is read.
type AccessReader struct {
	PSP      uuid.UUID
	Provider Provider
	armed    MerchantPullClients
	// Unread is why the PSP is not read; "" when it is armed.
	Unread string
}

// AccessReader arms one PSP for an access report, as the verifier does.
func (b MerchantFetcherBuilder) AccessReader(ctx context.Context, mid billing.MerchantID, psp uuid.UUID) AccessReader {
	armed, provider, arming := b.ArmPSP(ctx, mid, psp)
	r := AccessReader{PSP: psp, Provider: provider, armed: armed}
	switch arming {
	case PSPUnarmed:
		r.Unread = "unknown: no provider read; the PSP's credentials are not armed"
	case PSPArmingUnavailable:
		r.Unread = "unknown: no provider read; the merchant's configuration could not be read"
	}
	return r
}

// ReadAccess reads one PSP's subjects from their provider and concludes each,
// in subjects' order. It writes nothing; a read that fails leaves its
// subjects unread.
func ReadAccess(ctx context.Context, d *db.DB, r AccessReader, subjects []*AccessSubject, now time.Time) ([]AccessLine, error) {
	lines := make([]AccessLine, len(subjects))
	var nmiAt []int
	for i, s := range subjects {
		switch {
		case s.recordedOnly():
			lines[i] = concludeRecorded(s, now)
		case strings.TrimSpace(s.Sub.RailSubscriptionID) == "":
			lines[i] = s.line(billing.AccessLegacyClaim, "the provider holds no object OpenRails knows of it; only its record holds the access", billing.AccessProvider{Source: billing.AccessSourceNone, Status: billing.AccessProviderUnknown})
		case r.Unread != "":
			lines[i] = s.line(billing.AccessUnread, r.Unread, billing.AccessProvider{Source: billing.AccessSourceNone, Status: billing.AccessProviderUnknown})
		case r.Provider == ProviderNMI:
			nmiAt = append(nmiAt, i)
		default:
			lines[i] = probeAccess(ctx, r, s, now)
		}
	}
	if len(nmiAt) > 0 {
		client, _ := NMIReader(r.armed)
		for len(nmiAt) > 0 {
			n := min(len(nmiAt), nmiAccessChunk)
			readNMIAccess(ctx, d, client, subjects, lines, nmiAt[:n], now)
			nmiAt = nmiAt[n:]
		}
	}
	for i := range lines {
		if err := proposeAccess(ctx, d, r, &lines[i], now); err != nil {
			return nil, err
		}
	}
	return lines, nil
}

// unheldSchedule is a schedule NMI answers it never held under this key
// (E_NOT_FOUND): another gateway's id, or another account's key, so nothing.
const unheldSchedule = "unknown: NMI holds no schedule of this id under this key, which proves nothing of it"

// nmiAccessChunk is how many NMI schedules one read covers.
const nmiAccessChunk = nmi.MaxQueryIDs

// readNMIAccess reads the schedules at idx in one recurring report and one
// transaction query, as the verifier does, and concludes each.
func readNMIAccess(ctx context.Context, d *db.DB, client *nmi.NMIClient, subjects []*AccessSubject, lines []AccessLine, idx []int, now time.Time) {
	subs := make([]*models.Subscription, 0, len(idx))
	since := now
	for _, i := range idx {
		subs = append(subs, subjects[i].Sub)
		since = minTime(since, subjects[i].readSince(now))
	}
	unread := func(i int, err error) {
		lines[i] = subjects[i].line(billing.AccessUnread, "unknown: the provider read failed: "+truncate(err.Error(), 400), billing.AccessProvider{Source: billing.AccessSourceNMISchedule, Status: billing.AccessProviderUnknown})
	}
	if client == nil {
		for _, i := range idx {
			unread(i, errors.New("the PSP has no NMI reader"))
		}
		return
	}
	snaps, err := readNMISchedules(ctx, d, client, subs, since, now)
	// A read with no approved charge is read back to the schedule's start.
	var back []*models.Subscription
	for _, i := range idx {
		s := subjects[i]
		if snap := snaps[s.Sub.ID]; snap != nil && snap.Capabilities.Subscriptions {
			if cover, known := providerCover(ProviderNMI, snap, s.hours, s.months); known && cover.none {
				back = append(back, s.Sub)
			}
		}
	}
	var older map[uuid.UUID]*RemoteSnapshot
	if len(back) > 0 {
		older, _, _ = readBack(ctx, d, client, back, now)
	}
	for _, i := range idx {
		s := subjects[i]
		snap := snaps[s.Sub.ID]
		if snap == nil {
			if err == nil {
				err = errors.New("no answer for the schedule")
			}
			unread(i, err)
			continue
		}
		v := billing.AccessProvider{Source: billing.AccessSourceNMISchedule, ObjectID: strPtr(s.Sub.RailSubscriptionID), ReadAt: timePtr(snap.FetchedAt), Status: billing.AccessProviderEnded}
		remote := snapSubscription(snap, s.Sub)
		switch {
		case !snap.Capabilities.Subscriptions:
			lines[i] = s.line(billing.AccessUnread, unheldSchedule, billing.AccessProvider{Source: billing.AccessSourceNMISchedule, ObjectID: v.ObjectID, ReadAt: v.ReadAt, Status: billing.AccessProviderUnknown})
			continue
		case remote == nil:
			// Absent from the recurring report: only NMI's deletion record
			// ends it; E_NOT_FOUND proves nothing of it.
			rec, found, err := client.GetSubscription(ctx, s.Sub.RailSubscriptionID)
			switch {
			case err != nil:
				unread(i, err)
				continue
			case found:
				next, _ := rec.NextBilling()
				remote = &RemoteSubscription{RailSubscriptionID: s.Sub.RailSubscriptionID, Status: SubscriptionStatusUnknown}
				if !next.IsZero() {
					remote.Status, remote.NextBillingAt = SubscriptionStatusActive, &next
				}
			case strings.TrimSpace(rec.ID) == "":
				v.Status = billing.AccessProviderUnknown
				lines[i] = s.line(billing.AccessUnread, unheldSchedule, v)
				continue
			}
		}
		if remote != nil {
			v.Status, v.RawStatus, v.NextChargeAt = billing.AccessProviderUnknown, strPtr(string(remote.Status)), utcPtr(remote.NextBillingAt)
			if remote.NextBillingAt != nil {
				v.Status = billing.AccessProviderLive
			}
		}
		paidBy := snap
		if back := older[s.Sub.ID]; back != nil {
			paidBy = back
		}
		v.LastCharge = lastApproved(paidBy)
		var cover *paidCover
		if c, known := providerCover(ProviderNMI, paidBy, s.hours, s.months); known {
			cover = &c
		}
		lines[i] = concludeProvider(s, v, snap, cover, now)
	}
}

// probeAccess reads one CCBill or Stripe subscription by its id, as the
// verifier does, and concludes it.
func probeAccess(ctx context.Context, r AccessReader, s *AccessSubject, now time.Time) AccessLine {
	read := map[Provider]billing.AccessSource{ProviderCCBill: billing.AccessSourceCCBillStatus, ProviderStripe: billing.AccessSourceStripeSubscription}[r.Provider]
	if read == "" {
		read = billing.AccessSource(r.Provider)
	}
	prober := r.armed.Probers[r.Provider]
	if prober == nil {
		return s.line(billing.AccessUnread, "unknown: no provider read; the PSP has no reader for "+string(r.Provider), billing.AccessProvider{Source: read, Status: billing.AccessProviderUnknown})
	}
	snap, err := prober.ProbeSubscription(ctx, ProbeSubject{LocalID: s.Sub.ID, RailSubscriptionID: s.Sub.RailSubscriptionID,
		PeriodStart: s.Sub.CurrentPeriodStartsAt, PeriodEnd: s.Sub.CurrentPeriodEndsAt, ObservedAt: now})
	if err != nil {
		return s.line(billing.AccessUnread, "unknown: the provider read failed: "+truncate(err.Error(), 400), billing.AccessProvider{Source: read, Status: billing.AccessProviderUnknown})
	}
	v := billing.AccessProvider{Source: read, ObjectID: strPtr(s.Sub.RailSubscriptionID), ReadAt: timePtr(snap.FetchedAt), Status: billing.AccessProviderEnded}
	remote := snapSubscription(snap, s.Sub)
	if remote == nil {
		// A provider that holds no such subscription proves nothing of it.
		v.Status = billing.AccessProviderUnknown
		return s.line(billing.AccessUnread, "unknown: the provider holds no subscription of this id under this account, which proves nothing of it", v)
	}
	v.RawStatus = strPtr(normalizeRaw(remote))
	var cover *paidCover
	if c, known := providerCover(r.Provider, snap, s.hours, s.months); known {
		cover = &c
	}
	switch remote.Status {
	case SubscriptionStatusActive, SubscriptionStatusPastDue:
		v.Status, v.NextChargeAt = billing.AccessProviderLive, utcPtr(remote.NextBillingAt)
	case SubscriptionStatusCanceled:
		// CCBill's 1: not rebilling, its paid time kept.
		if stoppedRebillingOnly(r.Provider, remote) && remote.NextBillingAt != nil && remote.NextBillingAt.After(now) {
			v.Status = billing.AccessProviderLive
		}
	case SubscriptionStatusExpired:
	default:
		v.Status = billing.AccessProviderUnknown
	}
	v.LastCharge = lastApproved(snap)
	return concludeProvider(s, v, snap, cover, now)
}

// concludeRecorded concludes a subscription OpenRails charges from the
// charges it recorded: a Solana pull or transfer on chain, or a recorded
// approved charge, whose cycle covers now.
func concludeRecorded(s *AccessSubject, now time.Time) AccessLine {
	v := billing.AccessProvider{Source: billing.AccessSourceRecordedCharges, Status: billing.AccessProviderUnknown}
	var paidAt *time.Time
	switch {
	case s.Sub.Rail == models.RailSolana && s.SolanaPull != nil:
		v.Source, v.ObjectID, paidAt = billing.AccessSourceSolanaChain, strPtr(s.SolanaSignature), s.SolanaPull
	case s.Sub.Rail == models.RailSolana:
		v.Source = billing.AccessSourceSolanaChain
		if s.LastCharge != nil && s.ChargeOnChain {
			v.ObjectID, v.LastCharge, paidAt = strPtr(s.LastCharge.TransactionID), s.LastCharge, &s.LastCharge.At
		}
	case s.LastCharge != nil:
		v.ObjectID, v.LastCharge, paidAt = strPtr(s.LastCharge.TransactionID), s.LastCharge, &s.LastCharge.At
	}
	if paidAt == nil {
		reason := "no payment OpenRails recorded covers its access"
		if s.Sub.Rail == models.RailSolana {
			reason = "no payment on chain covers its access"
		}
		return s.line(billing.AccessLegacyClaim, reason, v)
	}
	if s.hours <= 0 && s.months <= 0 {
		return s.line(billing.AccessLegacyClaim, "its price names no cycle, so its payments' cover is unknown", v)
	}
	paid := addCycle(*paidAt, s.hours, s.months)
	v.Status, v.PaidThrough = billing.AccessProviderLive, &paid
	access := s.accessThrough()
	switch {
	case paid.Before(now):
		return s.line(billing.AccessLegacyClaim, "its latest payment covered only through "+day(paid), v)
	case access != nil && access.After(paid.Add(claimSlack)):
		return s.line(billing.AccessLegacyClaim, "its payments cover through "+day(paid)+", its record through "+day(*access), v)
	}
	return s.line(billing.AccessCurrent, "a payment covers it through "+day(paid), v)
}

// concludeProvider concludes a provider-run subscription from its provider's
// read, the provider winning for what it records: its schedule's state, its
// next charge and what its payments cover (cover, nil when the read cannot
// tell). A schedule whose record holds no approved charge since its start
// bounds nothing: what paid it is unknown.
func concludeProvider(s *AccessSubject, v billing.AccessProvider, snap *RemoteSnapshot, cover *paidCover, now time.Time) AccessLine {
	unpaid := cover != nil && cover.none
	if cover != nil && !cover.none {
		v.PaidThrough = timePtr(cover.end)
	}
	l := s.line("", "", v)
	l.snap = snap
	access := s.accessThrough()
	canceled := s.Sub.Status == models.StatusCanceled
	bound := v.PaidThrough
	if cover != nil && bound != nil {
		l.from = cover.startPtr()
	}
	if bound == nil && v.Status == billing.AccessProviderLive && !unpaid {
		bound = v.NextChargeAt
	}
	over := access != nil && bound != nil && access.After(bound.Add(claimSlack))
	shorten := func() {
		cut := maxTime(*bound, now)
		change := billing.AccessChangeShorten
		l.Change, l.AccessEndsAt, l.bound = &change, &cut, bound
	}
	live := v.Status == billing.AccessProviderLive
	switch ended := v.Status == billing.AccessProviderEnded || s.Sub.ProviderEndedAt != nil; {
	case ended && canceled && over:
		l.Verdict, l.Reason = billing.AccessEnded, "the provider ended it, and its record covers only through "+day(*bound)+", not "+day(*access)
		shorten()
	case ended && canceled:
		l.Verdict, l.Reason = billing.AccessEnded, "the provider ended it too; its access runs to its end"
	case ended && over:
		l.Verdict, l.Reason = billing.AccessEnded, "the provider ended it, and its record covers only through "+day(*bound)+", not "+day(*access)
		l.ends = true
		shorten()
	case ended:
		l.Verdict, l.Reason = billing.AccessEnded, "the provider ended it; its access runs to what was paid"
		l.ends = true
	case live && canceled:
		l.Verdict, l.Reason = billing.AccessConflict, "canceled here, but the provider still bills it: cancel it there, or restore it"
	case live && over:
		l.Verdict, l.Reason = billing.AccessConflict, "the provider records it paid through "+day(*bound)+", OpenRails through "+day(*access)
		shorten()
	case live && unpaid:
		l.Verdict, l.Reason = billing.AccessLegacyClaim, "its schedule is live, but its provider records no approved charge of it since its start: what paid it is unknown"
	case live && (bound == nil || bound.After(now)):
		l.Verdict, l.Reason = billing.AccessCurrent, "the provider confirms it"
		if bound != nil {
			l.Reason = "the provider confirms it through " + day(*bound)
		}
	case live:
		l.Verdict, l.Reason = billing.AccessLegacyClaim, "its schedule is live, but nothing the provider records covers now"
	default:
		l.Verdict, l.Reason = billing.AccessLegacyClaim, "the provider's read says nothing of its state"
	}
	return l
}

func snapSubscription(snap *RemoteSnapshot, sub *models.Subscription) *RemoteSubscription {
	for i := range snap.Subscriptions {
		if snap.Subscriptions[i].RailSubscriptionID == sub.RailSubscriptionID || len(snap.Subscriptions) == 1 {
			return &snap.Subscriptions[i]
		}
	}
	return nil
}

// lastApproved is the read's latest approved charge.
func lastApproved(snap *RemoteSnapshot) *billing.AccessCharge {
	var latest *RemoteTransaction
	for i := range snap.Transactions {
		t := &snap.Transactions[i]
		if t.Success && chargeAttempt(t.Type) && (latest == nil || t.OccurredAt.After(latest.OccurredAt)) {
			latest = t
		}
	}
	if latest == nil {
		return nil
	}
	out := &billing.AccessCharge{TransactionID: latest.TransactionID, At: latest.OccurredAt.UTC()}
	if latest.Currency != "" {
		if amount, err := moneyutil.RailMinorToNative(latest.Currency, moneyutil.Cents(latest.AmountCents)); err == nil {
			currency := catalog.Currency(latest.Currency)
			out.Amount, out.Currency = &amount, &currency
		}
	}
	return out
}

func normalizeRaw(r *RemoteSubscription) string {
	if r.RawStatus != "" {
		return r.RawStatus
	}
	return string(r.Status)
}

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func strPtr(s string) *string {
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	return &s
}

func timePtr(t time.Time) *time.Time {
	u := t.UTC()
	return &u
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// proposeAccess raises the line's change as a proposal: the decider's end of
// a live subscription its provider ended, or the provider's paid-through.
func proposeAccess(ctx context.Context, d *db.DB, r AccessReader, l *AccessLine, now time.Time) error {
	if l.Change == nil && !l.ends {
		return nil
	}
	s := l.Subject
	var end *Decision
	if l.ends && l.snap != nil {
		window, err := dunningWindowOf(ctx, d, s.Sub)
		if err != nil {
			return err
		}
		decision := Decide(SubscriptionStateOf(s.Sub), EvidenceBundle{Snapshot: l.snap, EvidenceFloor: EvidenceFloorFor(ctx, d, s.Sub.MerchantID)}, now, window)
		if decision.Kind == TransitionCancel {
			decision.Backfill = nil
			end = &decision
		} else if l.Change == nil {
			l.Reason += "; no end is proposed: " + decision.Reason
			return nil
		}
	}
	if l.Change == nil {
		change, ends := billing.AccessChangeEnd, s.accessThrough()
		if ends == nil || ends.Before(now) {
			ends = &now
		}
		l.Change, l.AccessEndsAt = &change, utcPtr(ends)
	}
	evidence := map[string]any{}
	if raw, err := json.Marshal(stableEvidence(l.Provider)); err == nil {
		_ = json.Unmarshal(raw, &evidence)
	}
	rv := s.Sub.RowVersion
	customer := billing.CustomerID(s.Sub.CustomerID)
	c := &Change{FindingChange: billing.FindingChange{Subject: subscriptionSubject(s.Sub.ID), CustomerID: &customer,
		From:       map[string]any{"status": string(s.Sub.Status), "access_through": timeOrNil(s.accessThrough())},
		To:         map[string]any{"access_ends_at": timeOrNil(l.AccessEndsAt)},
		Effects:    billing.ChangeEffects{EndsAccess: true},
		Basis:      billing.ChangeBasis{RowVersion: &rv},
		ObservedAt: now.UTC(),
		Evidence:   billing.ChangeEvidence{Read: "by_id", Provider: evidence}}}
	f := Finding{Provider: r.Provider, PSPID: r.PSP, SubjectKey: s.Sub.ID.String(), Severity: SeverityHigh, Status: FindingStatusReconcileRequired,
		Source: billing.ProposalSourceVerification, LocalEvidence: localAccessEvidence(l.Recorded), RemoteEvidence: evidence, Change: c}
	if *l.Change == billing.AccessChangeShorten {
		f.Type = FindingPaidThroughUncovered
		f.RecommendedAction = "its provider records it paid through " + day(*l.bound) + ", not " + day(*s.accessThrough()) + "; approving moves it there and ends access beyond it"
		c.Kind = billing.ChangeCorrectSubscription
		c.To["paid_through"] = timeOrNil(l.bound)
		c.Apply.Correct = &CorrectSubscriptionAction{SubscriptionID: s.Sub.ID, PaidThrough: utcPtr(l.bound), PaidFrom: utcPtr(l.from), End: end}
		if end != nil {
			c.To["status"] = "canceled"
		}
	} else {
		f.Type = FindingLocalActiveRemoteDead
		f.RecommendedAction = "its provider ended it; approving ends it here, its access running to what was paid"
		c.Kind = billing.ChangeCancelSubscription
		c.To["status"], c.To["transition"], c.To["reason"] = "canceled", end.Kind.String(), end.Reason
		c.Apply.Decide = &DecideAction{SubscriptionID: s.Sub.ID, Decision: *end}
	}
	l.Proposal = &f
	return nil
}

// stableEvidence is the read less its instant: a dismissed proposal is
// raised again only when the provider's record moves.
func stableEvidence(v billing.AccessProvider) billing.AccessProvider {
	v.ReadAt = nil
	return v
}

func localAccessEvidence(r billing.AccessRecorded) map[string]any {
	out := map[string]any{}
	if raw, err := json.Marshal(r); err == nil {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

// recordedOnly reports a subscription whose provider holds no schedule of
// it: OpenRails charges it (an engine schedule, a Solana pull), so its
// payments are what OpenRails recorded of them.
func (s *AccessSubject) recordedOnly() bool {
	return s.Sub.CollectionPolicy == models.CollectionPolicyEngine || s.Sub.Rail == models.RailSolana
}

// accessThrough is when the subscription's access ends as OpenRails records
// it: an ended one's end, else its paid period's.
func (s *AccessSubject) accessThrough() *time.Time {
	if s.Sub.Status == models.StatusCanceled {
		return s.Sub.EndedAt
	}
	return s.Sub.CurrentPeriodEndsAt
}

// cycle is the subscription's billing cycle; an unknown one reads a month.
func (s *AccessSubject) cycle() time.Duration {
	if c := cycleSpan(s.hours, s.months); c > 0 {
		return c
	}
	return 31 * 24 * time.Hour
}

// readSince is where a read of its payments starts: two cycles back.
func (s *AccessSubject) readSince(now time.Time) time.Time {
	return claimReadSince(now, s.cycle(), now)
}

// recorded is what OpenRails records of the subscription.
func (s *AccessSubject) recorded() billing.AccessRecorded {
	source := billing.AccessRecordProvider
	if s.Imported {
		source = billing.AccessRecordImport
	}
	return billing.AccessRecorded{Status: billing.SubscriptionStatus(s.Sub.Status), Source: source, AccessThrough: utcPtr(s.accessThrough()),
		PaidThroughClaim: s.ClaimedPaidThrough, EndClaim: s.ClaimedEndAt, ProviderEndedAt: utcPtr(s.Sub.ProviderEndedAt), LastCharge: s.LastCharge}
}

func (s *AccessSubject) line(verdict billing.AccessVerdict, reason string, provider billing.AccessProvider) AccessLine {
	return AccessLine{Subject: s, Verdict: verdict, Reason: reason, Recorded: s.recorded(), Provider: provider}
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// ErrNothingPaid refuses a paid-through at or before the subscription's
// known start: there is no paid period to place.
var ErrNothingPaid = errors.New("the provider's record covers nothing since the subscription started")

// CorrectPaidThrough moves sub's paid-through to paid, its provider's
// record, its period starting at paidFrom, the charge that paid it (nil:
// unknown, never derived from a cycle; never before a known start); access
// beyond it ends.
func CorrectPaidThrough(ctx context.Context, d *db.DB, lc *subscriptions.SubscriptionLifecycleService, sub *models.Subscription, paidFrom *time.Time, paid, now time.Time) (*models.Subscription, error) {
	if sub.StartedAt != nil && !paid.After(*sub.StartedAt) {
		return nil, ErrNothingPaid
	}
	var start *time.Time
	if paidFrom != nil && paidFrom.Before(paid) {
		at := paidFrom.UTC()
		if sub.StartedAt != nil && at.Before(*sub.StartedAt) {
			at = sub.StartedAt.UTC()
		}
		start = &at
	}
	return lc.CorrectPaidThrough(ctx, d, sub.ID, start, paid.UTC(), now)
}
