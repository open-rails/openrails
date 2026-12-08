package subscriptions

import (
	"strings"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/require"
)

func TestBuildAndDecodeUpdatePlan(t *testing.T) {
	owner := solanago.NewWallet().PublicKey()
	planPDA, _, err := DerivePlanPDA(owner, 42)
	require.NoError(t, err)
	eventAuth, _, err := DeriveEventAuthority()
	require.NoError(t, err)

	p1 := solanago.NewWallet().PublicKey()
	p2 := solanago.NewWallet().PublicKey()
	p3 := solanago.NewWallet().PublicKey()

	params := UpdatePlanParams{
		Owner:               owner,
		PlanPDA:             planPDA,
		EventAuthority:      eventAuth,
		Status:              PlanStatusActive,
		EndTs:               1_900_000_000,
		Pullers:             [4]solanago.PublicKey{p2, p3},
		MetadataURI:         "https://example.com/plan/v2.json",
		ExpectedCreatedAt:   1_700_000_000,
		ExpectedEndTs:       2_000_000_000,
		ExpectedPullers:     [4]solanago.PublicKey{p1},
		ExpectedMetadataURI: "https://example.com/plan/v1.json",
	}

	ix, err := BuildUpdatePlan(params)
	require.NoError(t, err)
	require.True(t, ix.ProgramID().Equals(ProgramID))

	accounts := ix.Accounts()
	require.Len(t, accounts, 4)
	require.True(t, accounts[0].PublicKey.Equals(owner))
	require.True(t, accounts[0].IsSigner)
	require.False(t, accounts[0].IsWritable)
	require.True(t, accounts[1].PublicKey.Equals(planPDA))
	require.False(t, accounts[1].IsSigner)
	require.True(t, accounts[1].IsWritable)
	require.True(t, accounts[2].PublicKey.Equals(eventAuth))
	require.False(t, accounts[2].IsSigner)
	require.False(t, accounts[2].IsWritable)
	require.True(t, accounts[3].PublicKey.Equals(ProgramID))
	require.False(t, accounts[3].IsSigner)
	require.False(t, accounts[3].IsWritable)

	raw, err := ix.Data()
	require.NoError(t, err)
	require.Len(t, raw, UpdatePlanDataSize)
	require.Equal(t, 538, len(raw))
	require.Equal(t, discUpdatePlan, raw[0])

	kind, ok := ParseInstructionKind(raw)
	require.True(t, ok)
	require.Equal(t, KindUpdatePlan, kind)

	decoded, err := DecodeUpdatePlanData(raw)
	require.NoError(t, err)
	require.Equal(t, params.Status, decoded.Status)
	require.Equal(t, params.EndTs, decoded.EndTs)
	require.Equal(t, params.Pullers, decoded.Pullers)
	require.Equal(t, params.MetadataURI, decoded.MetadataURI)
	require.Equal(t, params.ExpectedCreatedAt, decoded.ExpectedCreatedAt)
	require.Equal(t, params.ExpectedEndTs, decoded.ExpectedEndTs)
	require.Equal(t, params.ExpectedPullers, decoded.ExpectedPullers)
	require.Equal(t, params.ExpectedMetadataURI, decoded.ExpectedMetadataURI)
}

func TestBuildUpdatePlanRejectsOversizedMetadataURI(t *testing.T) {
	tooLong := strings.Repeat("a", metadataURILen+1)
	_, err := BuildUpdatePlan(UpdatePlanParams{MetadataURI: tooLong})
	require.Error(t, err)

	_, err = BuildUpdatePlan(UpdatePlanParams{ExpectedMetadataURI: tooLong})
	require.Error(t, err)
}

func TestDecodeUpdatePlanDataErrors(t *testing.T) {
	_, err := DecodeUpdatePlanData([]byte{discUpdatePlan})
	require.Error(t, err)

	badDisc := make([]byte, UpdatePlanDataSize)
	badDisc[0] = discCreatePlan
	_, err = DecodeUpdatePlanData(badDisc)
	require.Error(t, err)
}
