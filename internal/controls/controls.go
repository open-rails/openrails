// Package controls is each merchant's operator controls, columns of its
// billing.merchants row: how much OpenRails writes to its providers, the
// rebill brake on the charges OpenRails initiates for it, whether its
// destructive convergence runs, and its catalog's one writer. A new merchant
// is readonly, rebills held, disarmed and its catalog from a file until an
// operator changes them; each change is in the merchant's configuration
// history. A database the billing book was never armed in
// writes nothing: two live copies of one book would bill its customers twice.
package controls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
)

// Mode is ordered: ReadOnly < Limited < Full.
type Mode int8

const (
	// ReadOnly: no provider write, reactive or proactive.
	ReadOnly Mode = iota
	// Limited: reactive writes a person asked for; proactive ones wait.
	Limited
	// Full: every provider write.
	Full
)

// ParseMode reads full, limited or readonly.
func ParseMode(s string) (Mode, bool) {
	switch s {
	case "full":
		return Full, true
	case "limited":
		return Limited, true
	case "readonly":
		return ReadOnly, true
	}
	return ReadOnly, false
}

func (m Mode) String() string {
	switch m {
	case Full:
		return "full"
	case Limited:
		return "limited"
	}
	return "readonly"
}

// Posture is one merchant's effective provider writes.
type Posture struct {
	Mode Mode
	// Reason says why writes wait; empty at Full.
	Reason string
}

// ReadOnly: every provider write waits.
func (p Posture) ReadOnly() bool { return p.Mode == ReadOnly }

// Limited: proactive (system-origin) provider writes wait.
func (p Posture) Limited() bool { return p.Mode < Full }

// Reader is merchants' effective postures. View is one; Fixed is one for a
// wire with no database behind it.
type Reader interface {
	Posture(ctx context.Context, merchantID uuid.UUID) Posture
}

// Fixed is every merchant at one mode.
type Fixed Mode

// Posture is the fixed mode.
func (f Fixed) Posture(context.Context, uuid.UUID) Posture {
	if Mode(f) == Full {
		return Posture{Mode: Full}
	}
	return Posture{Mode(f), "writes are fixed at " + Mode(f).String()}
}

// Controls is one merchant's controls as stored.
type Controls struct {
	Writes           Mode
	RebillsHeld      bool
	DestructiveArmed bool
	// CatalogSource is the catalog's one writer: a file or the dashboard.
	CatalogSource billing.CatalogSource
	// FirstPullCompletedAt is when a completed pull first surveyed the
	// merchant; nil before.
	FirstPullCompletedAt *time.Time
	// ChangedBy, Reason and ChangedAt are the last change the history
	// records; empty before one.
	ChangedBy string
	Reason    string
	ChangedAt time.Time
	// BookArmed: this database is the billing book's live copy.
	BookArmed bool
	// ReplicasDisagree names what the processes running OpenRails on this
	// database disagree on that the merchant's provider writes depend on;
	// empty when they agree.
	ReplicasDisagree string
}

// Posture is the controls' effective writes: readonly in a copy of the book,
// and while the replicas disagree on what the merchant's writes depend on.
func (c Controls) Posture() Posture {
	if !c.BookArmed {
		return Posture{ReadOnly, "this database is a copy of the billing book: run `openrails book arm` once it is the only live copy"}
	}
	if c.ReplicasDisagree != "" {
		return Posture{ReadOnly, "the processes running OpenRails on this database disagree on its " + c.ReplicasDisagree + ": give every one the same, and writes resume"}
	}
	if c.Writes == Full {
		return Posture{Mode: Full}
	}
	reason := "the merchant's writes are " + c.Writes.String()
	if c.Reason != "" {
		reason += " (" + c.Reason + ")"
	}
	return Posture{c.Writes, reason + ": `openrails merchant writes full` restores them"}
}

// Load reads merchantID's controls.
func Load(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (Controls, error) {
	row, err := q.GetMerchantControls(ctx, &merchantID)
	if err != nil {
		return Controls{}, fmt.Errorf("read merchant controls: %w", err)
	}
	writes, ok := ParseMode(row.Writes)
	if !ok {
		return Controls{}, fmt.Errorf("unknown stored writes %q", row.Writes)
	}
	source, err := q.GetCatalogSource(ctx, merchantID)
	if err != nil {
		return Controls{}, fmt.Errorf("read merchant catalog source: %w", err)
	}
	c := Controls{Writes: writes, RebillsHeld: row.RebillsHeld, DestructiveArmed: row.DestructiveArmed, CatalogSource: billing.CatalogSource(source),
		FirstPullCompletedAt: row.FirstPullCompletedAt, BookArmed: row.BookArmed, ReplicasDisagree: row.ReplicasDisagree}
	if row.ChangedBy != nil && row.Reason != nil && row.ChangedAt != nil {
		c.ChangedBy, c.Reason, c.ChangedAt = *row.ChangedBy, *row.Reason, *row.ChangedAt
	}
	return c, nil
}

// View reads merchants' controls from the database. It fails closed: without
// a database, or when the controls cannot be read, writes are readonly and
// rebills held.
type View struct {
	DB *db.DB
}

// Get is merchantID's controls; unreadable controls are an error.
func (v View) Get(ctx context.Context, merchantID uuid.UUID) (Controls, error) {
	if v.DB == nil {
		return Controls{}, errors.New("merchant controls unreadable (no database wired)")
	}
	return Load(ctx, v.DB.Gen(ctx), merchantID)
}

// Posture is merchantID's effective writes.
func (v View) Posture(ctx context.Context, merchantID uuid.UUID) Posture {
	c, err := v.Get(ctx, merchantID)
	if err != nil {
		return Posture{ReadOnly, err.Error()}
	}
	return c.Posture()
}

// Read is merchantID's effective writes; unreadable controls are an error to
// retry, not a posture.
func (v View) Read(ctx context.Context, merchantID uuid.UUID) (Posture, error) {
	c, err := v.Get(ctx, merchantID)
	if err != nil {
		return Posture{}, err
	}
	return c.Posture(), nil
}

// ErrRebillsHeld refuses a merchant-initiated charge of a merchant whose
// rebills are held: it waits for their release.
var ErrRebillsHeld = errors.New(RebillsHeldPrefix)

// RebillsHeldPrefix begins the reason held rebills wait with: their release
// lifts that hold.
const RebillsHeldPrefix = "the merchant's rebills are held"

// RebillHold is why merchantID's merchant-initiated charges wait: empty when
// they may run. A customer-initiated charge never asks.
func (v View) RebillHold(ctx context.Context, merchantID uuid.UUID) string {
	c, err := v.Get(ctx, merchantID)
	switch {
	case err != nil:
		return "rebills wait: " + err.Error()
	case c.RebillsHeld:
		return RebillsHeldReason(c)
	}
	return ""
}

// RebillsHeldReason says why held rebills wait.
func RebillsHeldReason(c Controls) string {
	reason := RebillsHeldPrefix
	if c.Reason != "" {
		reason += " (" + c.Reason + ")"
	}
	return reason + ": `openrails merchant rebills release` resumes them"
}

// Change is what a change of controls sets; a nil field stays as it is.
type Change struct {
	Writes           *Mode
	RebillsHeld      *bool
	DestructiveArmed *bool
	CatalogSource    *billing.CatalogSource
}

// Set applies change to merchantID's controls in q's transaction and records
// it in the merchant's configuration history. changed is false when every
// control already had its value: nothing is written then.
func Set(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, change Change, by, reason string, at time.Time) (after Controls, changed bool, err error) {
	by, reason = strings.TrimSpace(by), strings.TrimSpace(reason)
	if by == "" || reason == "" {
		return Controls{}, false, errors.New("a change of merchant controls needs who made it and why")
	}
	if err := q.LockMerchantControls(ctx, merchantID); err != nil {
		return Controls{}, false, err
	}
	before, err := Load(ctx, q, merchantID)
	if err != nil {
		return Controls{}, false, err
	}
	after = before
	fields := map[string]history.FieldChange{}
	if change.Writes != nil && *change.Writes != before.Writes {
		after.Writes = *change.Writes
		fields["writes"] = field(before.Writes.String(), after.Writes.String())
	}
	if change.RebillsHeld != nil && *change.RebillsHeld != before.RebillsHeld {
		after.RebillsHeld = *change.RebillsHeld
		fields["rebills_held"] = field(before.RebillsHeld, after.RebillsHeld)
	}
	if change.DestructiveArmed != nil && *change.DestructiveArmed != before.DestructiveArmed {
		after.DestructiveArmed = *change.DestructiveArmed
		fields["destructive_armed"] = field(before.DestructiveArmed, after.DestructiveArmed)
	}
	if change.CatalogSource != nil && *change.CatalogSource != before.CatalogSource {
		if *change.CatalogSource != billing.CatalogSourceFile && *change.CatalogSource != billing.CatalogSourceDashboard {
			return Controls{}, false, fmt.Errorf("catalog source %q is file or dashboard", *change.CatalogSource)
		}
		after.CatalogSource = *change.CatalogSource
		fields["catalog_source"] = field(before.CatalogSource, after.CatalogSource)
		if err := q.SetCatalogSource(ctx, gen.SetCatalogSourceParams{MerchantID: merchantID, CatalogSource: string(after.CatalogSource)}); err != nil {
			return Controls{}, false, err
		}
	}
	if len(fields) == 0 {
		return before, false, nil
	}
	after.ChangedBy, after.Reason, after.ChangedAt = by, reason, at.UTC().Truncate(time.Microsecond)
	fields["changed_by"] = field(before.ChangedBy, by)
	if before.ChangedBy == "" {
		fields["changed_by"] = history.FieldChange{After: mustJSON(by)}
	}
	if err := q.SetMerchantControls(ctx, gen.SetMerchantControlsParams{
		MerchantID: merchantID, Writes: after.Writes.String(), RebillsHeld: after.RebillsHeld, DestructiveArmed: after.DestructiveArmed,
	}); err != nil {
		return Controls{}, false, err
	}
	if after.Writes != before.Writes || after.DestructiveArmed != before.DestructiveArmed {
		if err := jobargs.WakeDisputeResponses(ctx, q); err != nil {
			return Controls{}, false, err
		}
	}
	// What the change lifts runs now: its hold's incident resolves, which
	// releases what it held, and the due work it held runs.
	lifts := false
	for _, control := range []string{incidents.ControlReadonly, incidents.ControlLimited, incidents.ControlDisarmed, incidents.ControlRebills} {
		if !before.Holds(control) || after.Holds(control) {
			continue
		}
		lifts = true
		if _, err := incidents.Resolve(ctx, q, merchantID, incidents.HoldControls, nil, control); err != nil {
			return Controls{}, false, err
		}
		if control == incidents.ControlReadonly {
			if err := WakeNotices(ctx, q, merchantID); err != nil {
				return Controls{}, false, err
			}
		}
	}
	if lifts {
		if err := QueueDue(ctx, q, merchantID); err != nil {
			return Controls{}, false, err
		}
	}
	provenance := history.ProvenanceAt(ctx, after.ChangedAt)
	provenance.Reason = reason
	if err := history.Record(ctx, q, merchantID, provenance, history.Entry{
		ObjectType: billing.LogObjectControls, ObjectID: merchantID.String(), Action: billing.LogActionUpdate,
		Changes: history.Fields{Version: history.Version, Fields: fields},
	}); err != nil {
		return Controls{}, false, err
	}
	return after, true, nil
}

// Apply is Set in a transaction of its own, in merchantID's scope.
func Apply(ctx context.Context, database *db.DB, merchantID billing.MerchantID, change Change, by, reason string, at time.Time) (after Controls, changed bool, err error) {
	err = database.MerchantTx(merchant.WithID(ctx, merchantID), func(ctx context.Context, tx pgx.Tx) error {
		after, changed, err = Set(ctx, database.NewWithPgxTx(tx).Gen(ctx), merchantID.UUID(), change, by, reason, at)
		return err
	})
	return after, changed, err
}

func field(before, after any) history.FieldChange {
	return history.FieldChange{Before: mustJSON(before), After: mustJSON(after)}
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v) // strings and booleans always encode
	return raw
}

// BookArmed reports whether this database is the one the billing book was
// armed in.
func BookArmed(ctx context.Context, q *gen.Queries) (bool, error) {
	return q.GetBookArmed(ctx)
}

// ArmBook records database as the billing book's one live copy, armed by who
// attests that every other copy is stopped, and in the same commit wakes what
// the copy held. database's River producer queues that work: the standalone
// CLI binds one first, an engine has its own.
func ArmBook(ctx context.Context, database *db.DB, by string, at time.Time) error {
	by = strings.TrimSpace(by)
	if by == "" {
		return errors.New("arming the book needs who armed it")
	}
	armedAt := at.UTC()
	return database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if err := q.ArmBook(ctx, gen.ArmBookParams{ArmedBy: &by, ArmedAt: &armedAt}); err != nil {
			return err
		}
		if err := jobargs.WakeDisputeResponses(ctx, q); err != nil {
			return err
		}
		// A copy of the book held every merchant's writes: each merchant's that
		// its own writes no longer hold run.
		open, err := q.ListOpenControlHolds(ctx, []string{incidents.ControlReadonly, incidents.ControlLimited})
		if err != nil {
			return err
		}
		for _, f := range open {
			c, err := Load(ctx, q, f.MerchantID)
			if err != nil {
				return err
			}
			if c.BookArmed = true; c.Holds(f.Subject) {
				continue
			}
			if _, err := incidents.Close(ctx, q, f.MerchantID, f.ID, incidents.StateResolved, "", "the book was armed"); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		return WakeAllNotices(ctx, q)
	})
}

// Holds reports whether the merchant's control (incidents.Control*) holds
// what it holds: readonly or limited writes (a copy of the book holds both),
// held rebills, disarmed destructive actions.
func (c Controls) Holds(control string) bool {
	switch control {
	case incidents.ControlReadonly:
		return !c.BookArmed || c.Writes == ReadOnly
	case incidents.ControlLimited:
		return !c.BookArmed || c.Writes != Full
	case incidents.ControlRebills:
		return c.RebillsHeld
	case incidents.ControlDisarmed:
		return !c.DestructiveArmed
	}
	return false
}
