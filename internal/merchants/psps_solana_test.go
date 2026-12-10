package merchants

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	testSolanaTreasuryA = "So11111111111111111111111111111111111111112"
	testSolanaTreasuryB = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	testSolanaTreasuryC = "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	testSolanaZeroKey   = "11111111111111111111111111111111"
)

func strPtr(s string) *string { return &s }

func TestValidateTreasuryUpdate(t *testing.T) {
	t.Run("nil treasury is unchanged", func(t *testing.T) {
		got, changed, err := validateTreasuryUpdate("solana", "solana", testSolanaTreasuryA, nil)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, testSolanaTreasuryA, got)
	})

	t.Run("same treasury including whitespace is a clean no-op", func(t *testing.T) {
		got, changed, err := validateTreasuryUpdate("solana", "solana", testSolanaTreasuryA, strPtr("  "+testSolanaTreasuryA+"  "))
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, testSolanaTreasuryA, got)
	})

	t.Run("new valid base58 pubkey accepted and trimmed", func(t *testing.T) {
		got, changed, err := validateTreasuryUpdate("solana", "solana", testSolanaTreasuryA, strPtr(" "+testSolanaTreasuryB+" "))
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, testSolanaTreasuryB, got)
	})

	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "empty", value: ""},
		{name: "whitespace", value: "   "},
		{name: "invalid base58", value: "not-a-valid-solana-pubkey!"},
		{name: "too short", value: "abc123"},
		{name: "zero pubkey", value: testSolanaZeroKey},
	} {
		t.Run("invalid solana address rejected/"+tc.name, func(t *testing.T) {
			_, _, err := validateTreasuryUpdate("solana", "solana", testSolanaTreasuryA, strPtr(tc.value))
			require.Error(t, err)
			var ae *apperr.Error
			require.ErrorAs(t, err, &ae)
			require.Equal(t, http.StatusBadRequest, ae.Status)
			require.Equal(t, billing.CodeInvalidParam, ae.Code)
			require.Equal(t, "treasury", ae.Param)
		})
	}

	for _, rail := range []string{"nmi", "stripe", "ccbill"} {
		t.Run("non-solana rail rejected/"+rail, func(t *testing.T) {
			for _, value := range []string{testSolanaTreasuryB, ""} {
				_, _, err := validateTreasuryUpdate(rail, rail, "acct_123", strPtr(value))
				require.Error(t, err)
				var ae *apperr.Error
				require.ErrorAs(t, err, &ae)
				require.Equal(t, http.StatusBadRequest, ae.Status)
				require.Equal(t, billing.CodeInvalidParam, ae.Code)
				require.Equal(t, "treasury", ae.Param)
			}
		})
	}
}

func TestUpdatePSPArchivedWithTreasuryRefused(t *testing.T) {
	src := newMemWritableSource()
	cache := merchantdocs.NewCache(slog.New(slog.NewTextHandler(io.Discard, nil)), src)
	t.Cleanup(cache.Close)
	svc := &Service{config: cache, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	for _, archived := range []bool{true, false} {
		_, err := svc.UpdatePSP(t.Context(), billing.MerchantID(uuid.New()), billing.PSPID(uuid.New()), billing.UpdatePSPParams{
			Archived: &archived,
			Treasury: strPtr(testSolanaTreasuryB),
		})
		require.Error(t, err)
		var ae *apperr.Error
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadRequest, ae.Status)
		require.Equal(t, billing.CodeInvalidParam, ae.Code)
		require.Equal(t, "archived", ae.Param)
	}
}

func TestRefuseDuplicateDeclaredIdentity(t *testing.T) {
	psps := map[string]merchantdocs.Doc[merchantdocs.PSP]{
		"solana": {
			Revision: 1,
			Value:    merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryA},
		},
		"solana-backup": {
			Revision: 1,
			Value:    merchantdocs.PSP{Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB},
		},
		"solana-mainnet": {
			Revision: 1,
			Value:    merchantdocs.PSP{Rail: "solana", Environment: "mainnet", AccountID: testSolanaTreasuryC},
		},
	}

	// Collides with another label in the same money class (devnet -> devnet).
	err := refuseDuplicateDeclaredIdentity(psps, "solana", merchantdocs.PSP{
		Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryB,
	})
	require.ErrorIs(t, err, ErrPSPExists)

	// Collides with another label in the same money class (testnet shares non-live class with devnet).
	err = refuseDuplicateDeclaredIdentity(psps, "solana", merchantdocs.PSP{
		Rail: "solana", Environment: "testnet", AccountID: testSolanaTreasuryB,
	})
	require.ErrorIs(t, err, ErrPSPExists)

	// Same key is allowed.
	err = refuseDuplicateDeclaredIdentity(psps, "solana", merchantdocs.PSP{
		Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryA,
	})
	require.NoError(t, err)

	// Different money class (devnet vs mainnet) is allowed for the same merchant.
	err = refuseDuplicateDeclaredIdentity(psps, "solana", merchantdocs.PSP{
		Rail: "solana", Environment: "devnet", AccountID: testSolanaTreasuryC,
	})
	require.NoError(t, err)
}

func TestIsPSPOwnershipRejection(t *testing.T) {
	require.True(t, isPSPOwnershipRejection("the account belongs to another merchant's PSP"))
	require.True(t, isPSPOwnershipRejection("solana account X is already declared as psps/solana2; an account is one PSP"))
	require.True(t, isPSPOwnershipRejection("another current PSP of this merchant holds the key"))
	require.False(t, isPSPOwnershipRejection("Solana account network is fixed at testnet; cannot change it to devnet"))
	require.False(t, isPSPOwnershipRejection("treasury is not a Solana address"))
}

// memWritableSource is a minimal in-memory writable merchantdocs.Source with
// real per-document revision CAS for unit tests.
type memWritableSource struct {
	mu   sync.Mutex
	sets map[billing.MerchantID]merchantdocs.Set
}

func newMemWritableSource() *memWritableSource {
	return &memWritableSource{sets: map[billing.MerchantID]merchantdocs.Set{}}
}

func (m *memWritableSource) Writable() bool { return true }

func (m *memWritableSource) Load(_ context.Context, id billing.MerchantID) (merchantdocs.Set, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sets[id]; ok {
		return s.Clone(), nil
	}
	return merchantdocs.Set{}, nil
}

func (m *memWritableSource) PutMerchant(_ context.Context, id billing.MerchantID, doc merchantdocs.Merchant, cas int64) (merchantdocs.Doc[merchantdocs.Merchant], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	if s.Merchant.Revision != cas {
		return merchantdocs.Doc[merchantdocs.Merchant]{}, merchantdocs.ErrRevisionMismatch
	}
	written := merchantdocs.Doc[merchantdocs.Merchant]{Value: doc, Revision: cas + 1}
	s.Merchant = written
	s.HasMerchant = true
	m.sets[id] = s
	return written, nil
}

func (m *memWritableSource) PutPSP(_ context.Context, id billing.MerchantID, key string, doc merchantdocs.PSP, cas int64) (merchantdocs.Doc[merchantdocs.PSP], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	if s.PSPs == nil {
		s.PSPs = map[string]merchantdocs.Doc[merchantdocs.PSP]{}
	}
	k := strings.ToLower(strings.TrimSpace(key))
	if s.PSPs[k].Revision != cas {
		return merchantdocs.Doc[merchantdocs.PSP]{}, merchantdocs.ErrRevisionMismatch
	}
	written := merchantdocs.Doc[merchantdocs.PSP]{Value: clonePSP(doc), Revision: cas + 1}
	s.PSPs[k] = written
	m.sets[id] = s
	return written, nil
}

func (m *memWritableSource) DeletePSP(_ context.Context, id billing.MerchantID, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	delete(s.PSPs, strings.ToLower(strings.TrimSpace(key)))
	m.sets[id] = s
	return nil
}

func (m *memWritableSource) PutCustodian(_ context.Context, id billing.MerchantID, key string, doc merchantdocs.Custodian, cas int64) (merchantdocs.Doc[merchantdocs.Custodian], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	if s.Custodians == nil {
		s.Custodians = map[string]merchantdocs.Doc[merchantdocs.Custodian]{}
	}
	k := strings.ToLower(strings.TrimSpace(key))
	if s.Custodians[k].Revision != cas {
		return merchantdocs.Doc[merchantdocs.Custodian]{}, merchantdocs.ErrRevisionMismatch
	}
	written := merchantdocs.Doc[merchantdocs.Custodian]{Value: doc, Revision: cas + 1}
	s.Custodians[k] = written
	m.sets[id] = s
	return written, nil
}

func (m *memWritableSource) PutTaxProvider(_ context.Context, id billing.MerchantID, key string, doc merchantdocs.TaxProvider, cas int64) (merchantdocs.Doc[merchantdocs.TaxProvider], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	if s.TaxProviders == nil {
		s.TaxProviders = map[string]merchantdocs.Doc[merchantdocs.TaxProvider]{}
	}
	k := strings.ToLower(strings.TrimSpace(key))
	if s.TaxProviders[k].Revision != cas {
		return merchantdocs.Doc[merchantdocs.TaxProvider]{}, merchantdocs.ErrRevisionMismatch
	}
	written := merchantdocs.Doc[merchantdocs.TaxProvider]{Value: doc, Revision: cas + 1}
	s.TaxProviders[k] = written
	m.sets[id] = s
	return written, nil
}

func (m *memWritableSource) PutShippingProvider(_ context.Context, id billing.MerchantID, key string, doc merchantdocs.ShippingProvider, cas int64) (merchantdocs.Doc[merchantdocs.ShippingProvider], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sets[id].Clone()
	if s.ShippingProviders == nil {
		s.ShippingProviders = map[string]merchantdocs.Doc[merchantdocs.ShippingProvider]{}
	}
	k := strings.ToLower(strings.TrimSpace(key))
	if s.ShippingProviders[k].Revision != cas {
		return merchantdocs.Doc[merchantdocs.ShippingProvider]{}, merchantdocs.ErrRevisionMismatch
	}
	written := merchantdocs.Doc[merchantdocs.ShippingProvider]{Value: doc, Revision: cas + 1}
	s.ShippingProviders[k] = written
	m.sets[id] = s
	return written, nil
}

func (m *memWritableSource) Delete(_ context.Context, id billing.MerchantID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sets, id)
	return nil
}
