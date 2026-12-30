package controlplane

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

type fakeRenameStore struct {
	byID            map[billing.MerchantID]*merchants.Merchant
	owners          map[string]map[string]bool
	nameClaimErr    error
	renameCalls     int
	checkedCalls    int
	lastExpected    *billing.MerchantID
	checkedWasSet   bool
	ownerCheckCalls int
	nameClaimCalls  int
}

func newFakeRenameStore() *fakeRenameStore {
	return &fakeRenameStore{
		byID:   map[billing.MerchantID]*merchants.Merchant{},
		owners: map[string]map[string]bool{},
	}
}

func (f *fakeRenameStore) seed(m merchants.Merchant, owners ...string) billing.MerchantID {
	if m.ID.IsZero() {
		m.ID = billing.MerchantID(uuid.Must(uuid.NewV7()))
	}
	if m.Status == "" {
		m.Status = merchants.StatusActive
	}
	if m.Environment == "" {
		m.Environment = billing.MerchantEnvironmentLive
	}
	if m.PermissionGroupID == "" {
		m.PermissionGroupID = m.ID.String()
	}
	f.byID[m.ID] = cloneMerchant(&m)
	if len(owners) > 0 {
		set := map[string]bool{}
		for _, u := range owners {
			set[u] = true
		}
		f.owners[m.PermissionGroupID] = set
	}
	return m.ID
}

func (f *fakeRenameStore) Get(_ context.Context, id billing.MerchantID) (*merchants.Merchant, error) {
	m, ok := f.byID[id]
	if !ok || m.Status != merchants.StatusActive {
		return nil, billing.ErrMerchantNotFound
	}
	return cloneMerchant(m), nil
}

func (f *fakeRenameStore) HoldsMerchantOwner(_ context.Context, group, userID string) (bool, error) {
	f.ownerCheckCalls++
	return f.owners[group][userID], nil
}

func (f *fakeRenameStore) AuthorizeNameClaim(_ context.Context, _, _ string) error {
	f.nameClaimCalls++
	return f.nameClaimErr
}

func (f *fakeRenameStore) Rename(_ context.Context, id billing.MerchantID, name string) (*merchants.Merchant, error) {
	f.renameCalls++
	return f.applyRename(id, name)
}

func (f *fakeRenameStore) RenameChecked(_ context.Context, id billing.MerchantID, name string, expectedPaired *billing.MerchantID) (*merchants.Merchant, error) {
	f.checkedCalls++
	f.checkedWasSet = true
	if expectedPaired != nil {
		cp := *expectedPaired
		f.lastExpected = &cp
	} else {
		f.lastExpected = nil
	}
	return f.applyRename(id, name)
}

func (f *fakeRenameStore) applyRename(id billing.MerchantID, name string) (*merchants.Merchant, error) {
	m, ok := f.byID[id]
	if !ok || m.Status != merchants.StatusActive {
		return nil, billing.ErrMerchantNotFound
	}
	m.Slug = name
	if m.PairedMerchantID != nil {
		if twin, ok := f.byID[*m.PairedMerchantID]; ok && twin.Status == merchants.StatusActive {
			twin.Slug = name
		}
	}
	return cloneMerchant(m), nil
}

func seedPairedBooks(store *fakeRenameStore, slug string, liveOwners, testOwners []string) (liveID, testID billing.MerchantID) {
	liveID = billing.MerchantID(uuid.Must(uuid.NewV7()))
	testID = billing.MerchantID(uuid.Must(uuid.NewV7()))
	store.seed(merchants.Merchant{
		ID:               liveID,
		Slug:             slug,
		Environment:      billing.MerchantEnvironmentLive,
		PairedMerchantID: &testID,
	}, liveOwners...)
	store.seed(merchants.Merchant{
		ID:               testID,
		Slug:             slug,
		Environment:      billing.MerchantEnvironmentTest,
		PairedMerchantID: &liveID,
	}, testOwners...)
	return liveID, testID
}

func TestRenameMerchantAuthorization(t *testing.T) {
	ctx := context.Background()

	t.Run("test-book-only owner cannot rename paired test book", func(t *testing.T) {
		store := newFakeRenameStore()
		liveID, testID := seedPairedBooks(store, "paired-shop", []string{"alice"}, []string{"bob"})

		_, err := renameMerchantIn(ctx, store, testID, "hijacked", "bob", false)
		if !errors.Is(err, billing.ErrDenied) {
			t.Fatalf("err = %v, want billing.ErrDenied", err)
		}
		if store.renameCalls != 0 || store.checkedCalls != 0 {
			t.Fatalf("rename must not execute when denied (rename=%d checked=%d)", store.renameCalls, store.checkedCalls)
		}
		if store.nameClaimCalls != 0 {
			t.Fatalf("name claim policy must not run before owner authorization")
		}
		if store.byID[liveID].Slug != "paired-shop" || store.byID[testID].Slug != "paired-shop" {
			t.Fatalf("slugs mutated on denied rename: live=%q test=%q", store.byID[liveID].Slug, store.byID[testID].Slug)
		}
	})

	t.Run("owner of both live and test books can rename paired test book", func(t *testing.T) {
		store := newFakeRenameStore()
		liveID, testID := seedPairedBooks(store, "paired-shop", []string{"alice"}, []string{"alice"})

		got, err := renameMerchantIn(ctx, store, testID, "renamed-shop", "alice", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != testID || got.Slug != "renamed-shop" {
			t.Fatalf("got = %+v, want test book renamed-shop", got)
		}
		if store.checkedCalls != 1 || store.renameCalls != 0 {
			t.Fatalf("checkedCalls=%d renameCalls=%d, want 1 and 0", store.checkedCalls, store.renameCalls)
		}
		if store.lastExpected == nil || *store.lastExpected != liveID {
			t.Fatalf("expectedPaired = %v, want %s", store.lastExpected, liveID)
		}
		if store.byID[liveID].Slug != "renamed-shop" || store.byID[testID].Slug != "renamed-shop" {
			t.Fatalf("expected both books renamed: live=%q test=%q", store.byID[liveID].Slug, store.byID[testID].Slug)
		}
	})

	t.Run("live-book owner can rename live book without test-book membership", func(t *testing.T) {
		store := newFakeRenameStore()
		liveID, testID := seedPairedBooks(store, "paired-shop", []string{"alice"}, nil)

		got, err := renameMerchantIn(ctx, store, liveID, "live-renamed", "alice", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != liveID || got.Slug != "live-renamed" {
			t.Fatalf("got = %+v, want live book live-renamed", got)
		}
		if store.renameCalls != 1 || store.checkedCalls != 0 {
			t.Fatalf("renameCalls=%d checkedCalls=%d, want 1 and 0", store.renameCalls, store.checkedCalls)
		}
		if store.byID[liveID].Slug != "live-renamed" || store.byID[testID].Slug != "live-renamed" {
			t.Fatalf("expected both books renamed: live=%q test=%q", store.byID[liveID].Slug, store.byID[testID].Slug)
		}
	})

	t.Run("unpaired standalone test-book owner can rename it with nil paired expectation", func(t *testing.T) {
		store := newFakeRenameStore()
		standaloneID := store.seed(merchants.Merchant{
			Slug:        "sandbox-only",
			Environment: billing.MerchantEnvironmentTest,
		}, "bob")

		got, err := renameMerchantIn(ctx, store, standaloneID, "sandbox-renamed", "bob", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != standaloneID || got.Slug != "sandbox-renamed" {
			t.Fatalf("got = %+v, want standalone test book sandbox-renamed", got)
		}
		if store.checkedCalls != 1 || !store.checkedWasSet || store.lastExpected != nil {
			t.Fatalf("expected RenameChecked with nil expectedPaired, got calls=%d expected=%v", store.checkedCalls, store.lastExpected)
		}
	})

	t.Run("paired test-book owner is denied when paired live book is missing or soft-deleted", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			deleted bool
		}{
			{name: "missing", deleted: false},
			{name: "soft-deleted", deleted: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				store := newFakeRenameStore()
				missingLiveID := billing.MerchantID(uuid.Must(uuid.NewV7()))
				if tc.deleted {
					store.seed(merchants.Merchant{
						ID:          missingLiveID,
						Slug:        "retired-shop",
						Environment: billing.MerchantEnvironmentLive,
						Status:      merchants.StatusDeleted,
					}, "bob")
				}
				testID := store.seed(merchants.Merchant{
					Slug:             "retired-shop",
					Environment:      billing.MerchantEnvironmentTest,
					PairedMerchantID: &missingLiveID,
				}, "bob")

				_, err := renameMerchantIn(ctx, store, testID, "orphaned-rename", "bob", false)
				if !errors.Is(err, billing.ErrDenied) {
					t.Fatalf("err = %v, want billing.ErrDenied", err)
				}
				if store.renameCalls != 0 || store.checkedCalls != 0 {
					t.Fatalf("rename must not execute when paired live book is unavailable")
				}
			})
		}
	})

	t.Run("operator can rename paired test book without owner or name-claim checks", func(t *testing.T) {
		store := newFakeRenameStore()
		store.nameClaimErr = billing.ErrMerchantSlugReserved
		liveID, testID := seedPairedBooks(store, "paired-shop", []string{"alice"}, []string{"bob"})

		got, err := renameMerchantIn(ctx, store, testID, "operator-renamed", "", true)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.ID != testID || got.Slug != "operator-renamed" {
			t.Fatalf("got = %+v, want operator-renamed", got)
		}
		if store.ownerCheckCalls != 0 || store.nameClaimCalls != 0 {
			t.Fatalf("operator rename must bypass owner/name-claim checks (owner=%d nameClaim=%d)", store.ownerCheckCalls, store.nameClaimCalls)
		}
		if store.renameCalls != 1 || store.checkedCalls != 0 {
			t.Fatalf("renameCalls=%d checkedCalls=%d, want 1 and 0", store.renameCalls, store.checkedCalls)
		}
		if store.byID[liveID].Slug != "operator-renamed" || store.byID[testID].Slug != "operator-renamed" {
			t.Fatalf("expected both books renamed: live=%q test=%q", store.byID[liveID].Slug, store.byID[testID].Slug)
		}
	})
}
