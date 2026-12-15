// Package holds is the one gate held work goes through: the merchant's
// controls, and the open holding incidents of the merchant and of the
// deployment, each holding a class of work (incidents.Hold). Work a hold
// stops is parked on its incident (actions.blocked_by,
// psp_reads.blocked_by) and polls nothing; closing the incident, however it
// closes, releases it (internal/incidents).
//
// A hold that is a setting or live state the gate reads (a merchant's
// control, the replicas' agreement) opens its incident when it first parks
// work (Park). The others are opened by what finds them: a breaker trip, an
// erasure budget, a PSP's credentials, availability or staleness, a Solana
// plan's owner. Recheck resolves the holds that cleared by themselves, at a
// cost of the open holds, never of the work they hold.
package holds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
)

// The breaker's classes, a hold.breaker incident's subject.
const (
	// BreakerActions is every destructive action but a decline cleanup or
	// automated card retention erasure.
	BreakerActions = "actions"
	// BreakerCleanup removes the vault a declined card left: an allowance of
	// its own, held by the actions' trips too.
	BreakerCleanup = "decline_cleanup"
	// BreakerCardRetention is the retention-only circuit breaker for automated
	// vault dead-card retention erasure: tripping it halts only card retention
	// and never blocks subscription cancels or other destructive actions.
	BreakerCardRetention = "card_retention"
)

// Work is what asks the gate.
type Work struct {
	Merchant uuid.UUID
	// Write: a provider write, which the merchant's controls, its replicas
	// and its PSP's holds hold.
	Write bool
	// PSP is the PSP it writes to; nil for none.
	PSP *uuid.UUID
	// System: OpenRails' own write, which no person asked for.
	System bool
	// Armed: a write the merchant's destructive arming holds.
	Armed bool
	// Breaker is the breaker class it spends from (Breaker*); empty for
	// none.
	Breaker string
	// Erasure: a contact erasure.
	Erasure bool
}

// Hold is what holds work: its incident, open (ID) or for Park to open.
type Hold struct {
	ID       uuid.UUID
	Merchant uuid.UUID
	Type     string
	PSP      *uuid.UUID
	Subject  string
	// Reason says why the work waits.
	Reason string
	// Action and Evidence open its incident.
	Action   string
	Evidence map[string]any
}

// Held reports a hold, not the zero Hold.
func (h Hold) Held() bool { return h.Type != "" }

func (h Hold) same(f gen.BillingIncident) bool {
	return f.Type == h.Type && f.Subject == h.Subject && f.MerchantID != nil && *f.MerchantID == h.Merchant &&
		(f.PspID == nil) == (h.PSP == nil) && (h.PSP == nil || *f.PspID == *h.PSP)
}

// Control is a hold of the merchant's control (incidents.Control*).
func Control(merchant uuid.UUID, control, reason string) Hold {
	return Hold{Merchant: merchant, Type: incidents.HoldControls, Subject: control, Reason: reason, Action: controlAction(control),
		Evidence: map[string]any{"control": control}}
}

// Replicas is the hold of the merchant's writes while the replicas disagree
// on what they depend on.
func Replicas(merchant uuid.UUID, reason string) Hold {
	return Hold{Merchant: merchant, Type: incidents.ReplicasDisagree, Reason: reason,
		Action: "Provider writes wait: " + reason + ".", Evidence: map[string]any{"writes_wait": true}}
}

// PSPCredentials is the hold of the merchant's PSP while its credentials
// cannot be used.
func PSPCredentials(merchant, psp uuid.UUID, reason string) Hold {
	return Hold{Merchant: merchant, Type: incidents.HoldPSPCredentials, PSP: &psp, Reason: reason,
		Action:   "Operations and reads of this PSP wait for credentials it can use: add or correct its credentials; they then run at once.",
		Evidence: map[string]any{"psp_id": billing.PSPID(psp).String(), "detail": reason}}
}

const credentialsRefused = "provider_refused"

// PSPCredentialsRefused waits for configuration recovery after a provider
// refusal. A configured key or successful read does not prove write access.
func PSPCredentialsRefused(merchant, psp uuid.UUID, reason string) Hold {
	h := PSPCredentials(merchant, psp, reason)
	h.Evidence[credentialsRefused] = true
	return h
}

func refusedCredentials(f gen.BillingIncident) bool {
	var refusal struct {
		Refused bool `json:"provider_refused"`
	}
	return json.Unmarshal(f.Evidence, &refusal) == nil && refusal.Refused
}

// UnavailableAfter is how long a PSP fails to answer before what needs it
// waits on it instead of retrying.
const UnavailableAfter = time.Hour

// PSPUnavailable is the hold of the merchant's PSP while it does not answer.
func PSPUnavailable(merchant, psp uuid.UUID, since time.Time) Hold {
	return Hold{Merchant: merchant, Type: incidents.PSPUnavailable, PSP: &psp,
		Reason:   "the PSP has not answered since " + since.UTC().Format(time.RFC3339),
		Action:   "Provider operations of this PSP wait for it to answer again; its next answer runs them.",
		Evidence: map[string]any{"psp_id": billing.PSPID(psp).String(), "failing_since": since.UTC()}}
}

// SolanaPlanOwner is the hold of the renewal pulls of the Solana plans owner
// owns while no listed cranker is authorized to pull them (neither owner nor
// any on-chain Pullers[4] entry).
func SolanaPlanOwner(merchant uuid.UUID, owner, reason string) Hold {
	return Hold{Merchant: merchant, Type: incidents.SolanaPlanOwner, Subject: owner, Reason: reason,
		Action: fmt.Sprintf("Renewal pulls of the Solana plans owned by %s wait, signing nothing: no listed cranker holds that owner key or a whitelisted Pullers[4] key on chain. "+
			"A plan's owner is fixed when it is published: list a cranker holding that key in solana.owners or solana.crankers, or rotate Pullers[4] with `openrails solana sync-pullers`; they then run at once.", owner),
		Evidence: map[string]any{"owner": owner}}
}

// Of is the hold of an open holding incident.
func Of(f gen.BillingIncident) Hold {
	h := Hold{ID: f.ID, Type: f.Type, PSP: f.PspID, Subject: f.Subject}
	if f.MerchantID != nil {
		h.Merchant = *f.MerchantID
	}
	h.Reason = fmt.Sprintf("held by incident %s (%s)", billing.IncidentID(f.ID), incidents.Label(f.Type))
	if f.ExpiresAt != nil {
		h.Reason += "; it ends at " + f.ExpiresAt.UTC().Format(time.RFC3339) + " unless a person resolves it sooner"
	}
	return h
}

// Controls are the merchant's controls c that hold provider write w, each
// its hold: its writes (readonly, or a copy of the book, holds every one;
// below full the system's; disagreeing replicas every one), and its disarmed
// destructive actions a write arming holds.
func Controls(c controls.Controls, w Work) []Hold {
	if !w.Write {
		return nil
	}
	var out []Hold
	switch p := c.Posture(); {
	case c.BookArmed && c.ReplicasDisagree != "":
		out = append(out, Replicas(w.Merchant, PostureHoldPrefix+p.Mode.String()+": "+p.Reason))
	case p.ReadOnly():
		out = append(out, Control(w.Merchant, incidents.ControlReadonly, PostureHoldPrefix+p.Mode.String()+": "+p.Reason))
	case p.Limited() && w.System:
		out = append(out, Control(w.Merchant, incidents.ControlLimited, PostureHoldPrefix+p.Mode.String()+": "+p.Reason))
	}
	if !c.DestructiveArmed && w.Armed {
		out = append(out, Control(w.Merchant, incidents.ControlDisarmed, DisarmedPrefix+w.Merchant.String()+
			": what it would remove or stop waits. Review it, then `openrails merchant destructive arm --merchant <name> --by <you> --reason <why>`"))
	}
	return out
}

// MatchControlHold reports whether an open hold.controls incident holds w.
func MatchControlHold(f gen.BillingIncident, w Work) bool {
	if f.Type != incidents.HoldControls || !w.Write {
		return false
	}
	switch f.Subject {
	case incidents.ControlReadonly:
		return true
	case incidents.ControlLimited:
		return w.System
	case incidents.ControlDisarmed:
		return w.Armed
	}
	return false
}

// PostureHoldPrefix begins every reason the write posture holds work for.
const PostureHoldPrefix = "write posture "

// DisarmedPrefix begins the reason a disarmed merchant's destructive write
// waits with.
const DisarmedPrefix = "destructive actions are not armed for merchant "

// Open is the open holding incidents that hold w, oldest first: the
// merchant's, and the deployment's that hold every merchant's work. One past
// its expiry is listed: it holds until it is ended.
func Open(ctx context.Context, q *gen.Queries, w Work) ([]gen.BillingIncident, error) {
	rows, err := open(ctx, q, w.Merchant)
	out := rows[:0]
	for _, f := range rows {
		if holds(f, w) {
			out = append(out, f)
		}
	}
	return out, err
}

// open is the merchant's open holding incidents and the deployment's that
// hold every merchant's work.
func open(ctx context.Context, q *gen.Queries, merchant uuid.UUID) ([]gen.BillingIncident, error) {
	types, everywhere := incidents.Holding()
	rows, err := q.ListOpenHolds(ctx, gen.ListOpenHoldsParams{MerchantID: merchant, MerchantTypes: types, DeploymentTypes: everywhere})
	if err != nil {
		return nil, fmt.Errorf("read the open holds: %w", err)
	}
	return rows, nil
}

// onPSP reports w a write to the incident's PSP.
func onPSP(f gen.BillingIncident, w Work) bool {
	return w.PSP != nil && f.PspID != nil && *f.PspID == *w.PSP
}

// holds reports an open incident that holds w. A control's hold is read
// from the control itself (Controls), a Solana plan's owner by its pull.
func holds(f gen.BillingIncident, w Work) bool {
	t, _ := incidents.Lookup(f.Type)
	switch t.Hold {
	case incidents.HoldsWrites:
		return w.Write
	case incidents.HoldsPSP:
		return w.Write && onPSP(f, w)
	case incidents.HoldsPSPActing:
		return w.Write && onPSP(f, w) && (w.System || w.Breaker != "")
	case incidents.HoldsDestructive:
		return w.Breaker != "" && (f.Subject == BreakerActions || f.Subject == w.Breaker)
	case incidents.HoldsErasures:
		return w.Erasure
	}
	return false
}

// Check is the first hold on w at now: a control of c, else an open holding
// incident; the zero Hold when nothing holds it. A control's hold names its
// incident when it is open. A trip past its expiry no longer holds: the
// breaker ends it.
func Check(ctx context.Context, q *gen.Queries, c controls.Controls, w Work, now time.Time) (Hold, error) {
	rows, err := open(ctx, q, w.Merchant)
	if err != nil {
		return Hold{}, err
	}
	if held := Controls(c, w); len(held) > 0 {
		h := held[0]
		for _, f := range rows {
			if h.same(f) {
				h.ID = f.ID
			}
		}
		return h, nil
	}
	for _, f := range rows {
		if holds(f, w) && (f.ExpiresAt == nil || now.Before(*f.ExpiresAt)) {
			return Of(f), nil
		}
	}
	return Hold{}, nil
}

// Park opens h's incident unless h names one or it is open, in q's
// transaction, and answers it share-locked while that transaction lasts:
// work q parks on it is then seen by its release. pgx.ErrNoRows when the
// incident h names is no longer open.
func Park(ctx context.Context, q *gen.Queries, h Hold) (uuid.UUID, error) {
	if h.ID == uuid.Nil {
		var merchant *uuid.UUID
		if h.Merchant != uuid.Nil {
			merchant = &h.Merchant
		}
		f, err := q.GetIncidentByIdentity(ctx, gen.GetIncidentByIdentityParams{Type: h.Type, Subject: h.Subject, MerchantID: merchant, PspID: h.PSP})
		switch {
		case err == nil && f.State == incidents.StateOpen:
			if h.Evidence[credentialsRefused] != true || refusedCredentials(f) {
				h.ID = f.ID
			}
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return uuid.Nil, err
		}
	}
	if h.ID == uuid.Nil {
		evidence, err := json.Marshal(h.Evidence)
		if err != nil {
			return uuid.Nil, err
		}
		row, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: h.Merchant, Type: h.Type, PSP: h.PSP, Subject: h.Subject,
			Action: h.Action, Evidence: evidence})
		if err != nil {
			return uuid.Nil, fmt.Errorf("open the incident of %s: %w", h.Type, err)
		}
		h.ID = row.ID
	}
	return q.LockOpenHold(ctx, h.ID)
}

// RaiseItem records key, with facts, as an item h holds open (a held
// renewal, a held ending): its incident stays open while it does.
func RaiseItem(ctx context.Context, q *gen.Queries, h Hold, key string, facts map[string]any) error {
	body, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	evidence, err := json.Marshal(h.Evidence)
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: h.Merchant, Type: h.Type, PSP: h.PSP, Subject: h.Subject,
		Action: h.Action, Evidence: evidence}, incidents.Item{Key: key, Body: body})
	if err != nil {
		return fmt.Errorf("hold %s on %s: %w", key, h.Type, err)
	}
	return nil
}

// ClearItem clears the items keys h holds, the merchant's control's.
func ClearItem(ctx context.Context, q *gen.Queries, h Hold, keys ...string) error {
	_, err := incidents.ClearSubject(ctx, q, h.Merchant, h.Type, h.Subject, keys...)
	return err
}

// controlAction is what lifts a control's hold, in plain words.
func controlAction(control string) string {
	switch control {
	case incidents.ControlReadonly:
		return "Provider operations wait for the merchant's readonly writes: raise them (`openrails merchant writes limited` for what a person asked for, `full` for all) once it is safe; they then run at once."
	case incidents.ControlLimited:
		return "Operations OpenRails initiates wait for the merchant's limited writes: set them full (`openrails merchant writes full`), or release them (release_held), once it is safe; they then run at once."
	}
	return "Destructive provider operations wait while the merchant's destructive actions are disarmed: review them, then arm (`openrails merchant destructive arm`); they then run at once."
}
