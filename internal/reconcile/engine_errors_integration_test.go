//go:build integration

package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type stubEngineFetcher struct {
	snap *RemoteSnapshot
}

func (f stubEngineFetcher) Name() string { return string(ProviderNMI) }

func (f stubEngineFetcher) Capabilities() Capabilities { return f.snap.Capabilities }

func (f stubEngineFetcher) Fetch(context.Context, FetchParams) (*RemoteSnapshot, error) {
	return f.snap, nil
}

type failingDisputeRecorder struct {
	recordErr error
	verifyErr error
}

func (f failingDisputeRecorder) RecordPulledDisputes(context.Context, uuid.UUID, Provider, []json.RawMessage, DisputePullPolicy) error {
	return f.recordErr
}

func (f failingDisputeRecorder) VerifyUnverifiedDisputes(context.Context, uuid.UUID, Provider, DisputeByIDReader, *RemoteSnapshot, DisputePullPolicy) error {
	return f.verifyErr
}

func TestEngineRecordsSubStepErrorsInApplyErrors(t *testing.T) {
	now := time.Date(2026, time.December, 12, 12, 0, 0, 0, time.UTC)
	env := setupOrderTestEnv(t, "eng_substep", now)
	since := now.Add(-24 * time.Hour)
	until := now

	snap := &RemoteSnapshot{
		Provider: ProviderNMI,
		Capabilities: Capabilities{
			Subscriptions: true,
			Transactions:  true,
		},
		Coverage: SnapshotCoverage{
			SubscriptionsExhaustive:       false,
			TransactionsExhaustive:        true,
			TransactionsPaginatedComplete: true,
			TransactionWindowSince:        &since,
			TransactionWindowUntil:        &until,
		},
		Disputes: []json.RawMessage{json.RawMessage(`{"id":"dp_1"}`)},
	}

	eng := &Engine{
		Fetchers: map[Provider]RailFetcher{ProviderNMI: stubEngineFetcher{snap: snap}},
		Store:    &PGStore{DB: env.database},
		Local:    &PGLocalStateLoader{DB: env.database},
		Writer:   &PGLocalWriter{DB: env.database},
		Disputes: failingDisputeRecorder{
			recordErr: errors.New("dispute record db failure"),
			verifyErr: errors.New("dispute verify rpc failure"),
		},
		Now: func() time.Time { return now },
		Log: env.database.Log,
	}

	res, err := eng.Run(env.mctx, RunParams{
		Mode:      ModeEnforce,
		Providers: []Provider{ProviderNMI},
		PSPs: map[Provider]PSPBinding{
			ProviderNMI: {ID: env.pspID, Rail: "nmi", AccountID: "acct-test"},
		},
		Since: since,
		Until: until,
	})
	require.NoError(t, err)
	rep := res.Summary.Providers[string(ProviderNMI)]
	require.NotNil(t, rep)
	require.GreaterOrEqual(t, len(rep.ApplyErrors), 2, "sub-step failures must populate rep.ApplyErrors")
	require.Contains(t, rep.ApplyErrors[0], "record pulled disputes")
	require.Contains(t, rep.ApplyErrors[1], "verify unverified disputes")
	require.Equal(t, CoverageIncomplete, res.AppliedEventCoverage(ProviderNMI, since, until, Unchained),
		"sub-step errors in rep.ApplyErrors must hold applied watermark advancement")
}
