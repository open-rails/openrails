package reconcile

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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
)

// FindingRecord is a pull finding as its incident holds it: one proposal,
// in the status the engine reads (requires_review, reconcile_required,
// ignored when dismissed, fixed when resolved).
type FindingRecord struct {
	ID             uuid.UUID
	MerchantID     uuid.UUID
	Provider       Provider
	Type           FindingType
	CauseKey       string
	Severity       Severity
	Status         FindingStatus
	RequiresReview bool
	Evidence       map[string]any
	LocalEvidence  map[string]any
	RemoteEvidence map[string]any
	IntentEvidence map[string]any
	LastSeenRun    *uuid.UUID
	LastSeenAt     time.Time
	ResolvedAt     *time.Time
	// Resolution is "foreign" for a proposal dismissed by no one.
	Resolution string
	CreatedAt  time.Time
	PSPID      *uuid.UUID
	Change     *Change
}

// New reports a finding the raise that answered it created: first seen now.
func (r FindingRecord) New() bool { return r.CreatedAt.Equal(r.LastSeenAt) }

// Quiet reports a finding about a provider object this book did not create:
// informational, never told, never held against provider recovery.
func (r FindingRecord) Quiet() bool {
	quiet, _ := r.Evidence["quiet_foreign"].(bool)
	return quiet
}

// FindingRecordFromRow reads a proposal incident.
func FindingRecordFromRow(row gen.BillingIncident) FindingRecord {
	evidence := unmarshalEvidence(row.Evidence)
	provider, _ := evidence["provider"].(string)
	if row.Rail != nil {
		provider = *row.Rail
	}
	rec := FindingRecord{ID: row.ID, Provider: Provider(provider), Type: FindingType(row.Type), CauseKey: row.Subject,
		Severity: Severity(row.Severity), Evidence: evidence, LocalEvidence: nestedEvidence(evidence, "local"),
		RemoteEvidence: nestedEvidence(evidence, "remote"), IntentEvidence: nestedEvidence(evidence, "intent"),
		LastSeenRun: row.LastSeenRun, LastSeenAt: row.LastSeenAt, ResolvedAt: row.ResolvedAt, CreatedAt: row.CreatedAt, PSPID: row.PspID}
	if row.MerchantID != nil {
		rec.MerchantID = *row.MerchantID
	}
	switch row.State {
	case incidents.StateOpen:
		rec.Status, rec.RequiresReview = FindingStatusReconcileRequired, row.NeedsPerson
		if row.NeedsPerson {
			rec.Status = FindingStatusRequiresReview
		}
	case incidents.StateDismissed:
		rec.Status = FindingStatusIgnored
		if row.ResolvedBy == nil {
			rec.Resolution = "foreign"
		}
	default:
		rec.Status = FindingStatusFixed
	}
	if change, err := DecodeChange(row.Change); err == nil {
		rec.Change = change
	}
	return rec
}

// PGStore persists the pull engine's findings as incidents on a
// merchant-pinned connection.
type PGStore struct {
	DB  *db.DB
	Now func() time.Time
}

func marshalEvidence(m map[string]any) []byte {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(map[string]string{"evidence_encode_error": err.Error()})
	}
	return b
}

func unmarshalEvidence(b []byte) map[string]any {
	if len(b) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return map[string]any{"evidence_decode_error": err.Error()}
	}
	return m
}

func findingEvidence(f Finding) []byte {
	evidence := map[string]any{}
	if f.Provider != "" && f.Provider != "self" {
		evidence["provider"] = string(f.Provider)
	}
	if len(f.LocalEvidence) > 0 {
		evidence["local"] = f.LocalEvidence
	}
	if len(f.RemoteEvidence) > 0 {
		evidence["remote"] = f.RemoteEvidence
	}
	if len(f.IntentEvidence) > 0 {
		evidence["intent"] = f.IntentEvidence
	}
	if f.Provenance != "" {
		evidence["provenance"] = f.Provenance
	}
	if f.Quiet {
		evidence["quiet_foreign"] = true
	}
	return marshalEvidence(evidence)
}

func nestedEvidence(evidence map[string]any, key string) map[string]any {
	if len(evidence) == 0 {
		return nil
	}
	nested, _ := evidence[key].(map[string]any)
	return nested
}

// UpsertFinding raises f, one record of its cause, in run runID.
func (s *PGStore) UpsertFinding(ctx context.Context, runID uuid.UUID, f Finding) (FindingRecord, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return FindingRecord{}, err
	}
	var pspID *uuid.UUID
	if f.PSPID != uuid.Nil {
		pspID = &f.PSPID
	}
	proposal, err := proposalColumns(f)
	if err != nil {
		return FindingRecord{}, err
	}
	in := incidents.Incident{Merchant: tid.UUID(), Type: string(f.Type), PSP: pspID, Subject: f.SubjectKey, Severity: incidents.Severity(f.Severity),
		Repairing: f.Status == FindingStatusReconcileRequired || f.Quiet, Action: f.RecommendedAction, Evidence: findingEvidence(f), Run: &runID,
		Change: proposal.change, Source: proposal.source, EvidenceDigest: proposal.digest}
	row, err := incidents.Raise(ctx, s.DB.Gen(ctx), in, incidents.Item{Key: f.SubjectKey, Cleared: f.Status == FindingStatusAutoFixed})
	if err != nil {
		return FindingRecord{}, err
	}
	return FindingRecordFromRow(row), nil
}

// raiseProposal raises f, a proposal found outside a run, as its incident in
// the transaction q runs in.
func raiseProposal(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, f Finding) error {
	proposal, err := proposalColumns(f)
	if err != nil {
		return err
	}
	var psp *uuid.UUID
	if f.PSPID != uuid.Nil {
		psp = &f.PSPID
	}
	in := incidents.Incident{Merchant: merchantID, Type: string(f.Type), PSP: psp, Subject: f.SubjectKey, Severity: incidents.Severity(f.Severity),
		Repairing: f.Status == FindingStatusReconcileRequired || f.Quiet, Action: f.RecommendedAction, Evidence: findingEvidence(f),
		Change: proposal.change, Source: proposal.source, EvidenceDigest: proposal.digest}
	_, err = incidents.Raise(ctx, q, in)
	return err
}

type proposalCols struct {
	change []byte
	source string
	digest string
}

// proposalColumns are a finding's proposal columns: a pull.* finding names
// its source (the pull plane unless it says otherwise) and carries its change
// with the change's evidence digest.
func proposalColumns(f Finding) (proposalCols, error) {
	var out proposalCols
	if !strings.HasPrefix(string(f.Type), "pull.") {
		return out, nil
	}
	source := string(f.Source)
	if source == "" {
		source = string(billing.ProposalSourcePull)
	}
	out.source = source
	if f.Change == nil {
		return out, nil
	}
	raw, err := json.Marshal(f.Change)
	if err != nil {
		return out, fmt.Errorf("encode change: %w", err)
	}
	digest := f.Change.Digest()
	out.change, out.digest = raw, digest
	return out, nil
}

func (s *PGStore) ListActionablePullFindings(ctx context.Context, pspID uuid.UUID) ([]FindingRecord, error) {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return nil, scopeErr
	}
	rows, err := s.DB.Gen(ctx).ListActionableProposalsForPSP(ctx, gen.ListActionableProposalsForPSPParams{MerchantID: scopeMerchantID.UUID(), PspID: pspID})
	if err != nil {
		return nil, err
	}
	out := make([]FindingRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, FindingRecordFromRow(row))
	}
	return out, nil
}

// autoResolveBatch bounds one auto-resolve statement: the loop still resolves
// the whole backlog, as many short transactions instead of one that holds the
// incidents table for its length.
const autoResolveBatch = 1000

// AutoResolveVanished resolves the PSP's open or dismissed proposals of types
// this run did not raise.
func (s *PGStore) AutoResolveVanished(ctx context.Context, pspID uuid.UUID, runID uuid.UUID, types []FindingType) (int64, error) {
	tid, err := merchant.Require(ctx)
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(types))
	for _, t := range types {
		names = append(names, string(t))
	}
	var total int64
	for {
		var n int64
		err := db.Atomic(ctx, s.DB.Gen(ctx), func(q *gen.Queries) error {
			rows, err := q.ResolveVanishedProposals(ctx, gen.ResolveVanishedProposalsParams{MerchantID: tid.UUID(), PspID: pspID,
				RunID: &runID, Types: names, RowLimit: autoResolveBatch})
			if err != nil {
				return err
			}
			n = int64(len(rows))
			closed := make([]incidents.Closed, 0, len(rows))
			for _, r := range rows {
				closed = append(closed, incidents.Closed{Incident: r.BillingIncident, Before: r.PreviousState})
			}
			return incidents.Closing(ctx, q, closed)
		})
		total += n
		if err != nil {
			return total, err
		}
		if n < autoResolveBatch {
			return total, nil
		}
	}
}

func (s *PGStore) MarkFindingVanished(ctx context.Context, id uuid.UUID) error {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	_, err := incidents.Close(ctx, s.DB.Gen(ctx), scopeMerchantID.UUID(), id, incidents.StateResolved, "", "")
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

func (s *PGStore) MarkFindingAutoFixed(ctx context.Context, id uuid.UUID, resolutionEvidence map[string]any) error {
	scopeMerchantID, scopeErr := merchant.Require(ctx)
	if scopeErr != nil {
		return scopeErr
	}
	return db.Atomic(ctx, s.DB.Gen(ctx), func(q *gen.Queries) error {
		rows, err := q.ResolveIncidentRepaired(ctx, gen.ResolveIncidentRepairedParams{MerchantID: scopeMerchantID.UUID(), ID: id,
			ResolutionEvidence: marshalEvidence(resolutionEvidence)})
		if err != nil {
			return err
		}
		closed := make([]incidents.Closed, 0, len(rows))
		for _, r := range rows {
			closed = append(closed, incidents.Closed{Incident: r, Before: incidents.StateOpen})
		}
		return incidents.Closing(ctx, q, closed)
	})
}

func (s *PGStore) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC() //openrails:clock default when no clock is supplied
}

// Clock is the store's now.
func (s *PGStore) Clock() time.Time { return s.now() }
