package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchants"
)

type fakeProvisionStore struct {
	byID               map[billing.MerchantID]*merchants.Merchant
	groupMembers       map[string][]iam.GroupMember
	displayNames       map[billing.MerchantID]string
	displayWritable    bool
	lockCalls          int
	memberLookupCalls  int
	claimCalls         int
	createErrOnce      map[string]error
	raceWinnerOnCreate map[string]*merchants.Merchant
}

func newFakeProvisionStore() *fakeProvisionStore {
	return &fakeProvisionStore{
		byID:               map[billing.MerchantID]*merchants.Merchant{},
		groupMembers:       map[string][]iam.GroupMember{},
		displayNames:       map[billing.MerchantID]string{},
		displayWritable:    true,
		createErrOnce:      map[string]error{},
		raceWinnerOnCreate: map[string]*merchants.Merchant{},
	}
}

func cloneMerchant(m *merchants.Merchant) *merchants.Merchant {
	if m == nil {
		return nil
	}
	cp := *m
	if m.PairedMerchantID != nil {
		id := *m.PairedMerchantID
		cp.PairedMerchantID = &id
	}
	return &cp
}

func (f *fakeProvisionStore) seed(m merchants.Merchant, members ...iam.GroupMember) billing.MerchantID {
	if m.ID.IsZero() {
		m.ID = billing.MerchantID(uuid.Must(uuid.NewV7()))
	}
	if m.Status == "" {
		m.Status = merchants.StatusActive
	}
	if m.Environment == "" {
		m.Environment = billing.MerchantEnvironmentLive
	}
	f.byID[m.ID] = cloneMerchant(&m)
	if m.PermissionGroupID != "" && len(members) > 0 {
		f.groupMembers[m.PermissionGroupID] = append([]iam.GroupMember(nil), members...)
	}
	return m.ID
}

func (f *fakeProvisionStore) Get(_ context.Context, id billing.MerchantID) (*merchants.Merchant, error) {
	m, ok := f.byID[id]
	if !ok {
		return nil, billing.ErrMerchantNotFound
	}
	return cloneMerchant(m), nil
}

func (f *fakeProvisionStore) GetBySlugAndEnvironment(_ context.Context, slug string, env billing.MerchantEnvironment) (*merchants.Merchant, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	norm, err := billing.NormalizeMerchantEnvironment(env)
	if err != nil {
		return nil, billing.ErrMerchantNotFound
	}
	for _, m := range f.byID {
		if m.Status == merchants.StatusActive && m.Slug == slug && m.Environment == norm {
			return cloneMerchant(m), nil
		}
	}
	return nil, billing.ErrMerchantNotFound
}

func (f *fakeProvisionStore) Claim(ctx context.Context, slug string, env billing.MerchantEnvironment, ownerUserID, _ string) (*merchants.Merchant, error) {
	f.claimCalls++
	return f.Create(ctx, slug, env, ownerUserID, nil)
}

func (f *fakeProvisionStore) Create(_ context.Context, slug string, env billing.MerchantEnvironment, ownerUserID string, extraMembers []iam.GroupMember) (*merchants.Merchant, error) {
	slug = strings.ToLower(strings.TrimSpace(slug))
	norm, err := billing.NormalizeMerchantEnvironment(env)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", billing.ErrInvalid, err)
	}
	key := slug + ":" + string(norm)
	if winner, ok := f.raceWinnerOnCreate[key]; ok {
		delete(f.raceWinnerOnCreate, key)
		f.byID[winner.ID] = cloneMerchant(winner)
		return nil, billing.ErrMerchantNameTaken
	}
	if injected, ok := f.createErrOnce[key]; ok {
		delete(f.createErrOnce, key)
		return nil, injected
	}
	for _, existing := range f.byID {
		if existing.Status == merchants.StatusActive && existing.Slug == slug && existing.Environment == norm {
			return nil, billing.ErrMerchantNameTaken
		}
	}
	id := billing.MerchantID(uuid.Must(uuid.NewV7()))
	m := &merchants.Merchant{
		ID:                id,
		Slug:              slug,
		Environment:       norm,
		Status:            merchants.StatusActive,
		PermissionGroupID: id.String(),
	}
	var members []iam.GroupMember
	if owner := strings.TrimSpace(ownerUserID); owner != "" {
		members = append(members, iam.GroupMember{
			Subject: iam.UserSubject(owner),
			Role:    MerchantOwner,
		})
	}
	members = append(members, extraMembers...)
	f.groupMembers[m.PermissionGroupID] = members
	f.byID[id] = m

	// Mirror ControlPlane.createMerchant: auto-pair with an existing opposite-env twin if unpaired.
	otherEnv := billing.MerchantEnvironmentTest
	if norm == billing.MerchantEnvironmentTest {
		otherEnv = billing.MerchantEnvironmentLive
	}
	for _, candidate := range f.byID {
		if candidate.Status == merchants.StatusActive && candidate.Slug == slug && candidate.Environment == otherEnv && candidate.PairedMerchantID == nil {
			cid := candidate.ID
			mid := m.ID
			m.PairedMerchantID = &cid
			candidate.PairedMerchantID = &mid
			break
		}
	}
	return cloneMerchant(m), nil
}

func (f *fakeProvisionStore) Pair(_ context.Context, first, second billing.MerchantID) error {
	a, okA := f.byID[first]
	b, okB := f.byID[second]
	if !okA || !okB {
		return billing.ErrMerchantNotFound
	}
	if a.Slug != b.Slug {
		return fmt.Errorf("%w: slug mismatch", billing.ErrConflict)
	}
	if a.Environment == b.Environment {
		return fmt.Errorf("%w: same environment", billing.ErrConflict)
	}
	if a.PairedMerchantID != nil && *a.PairedMerchantID != second {
		return fmt.Errorf("%w: %s already paired", billing.ErrConflict, first)
	}
	if b.PairedMerchantID != nil && *b.PairedMerchantID != first {
		return fmt.Errorf("%w: %s already paired", billing.ErrConflict, second)
	}
	fid, sid := first, second
	a.PairedMerchantID = &sid
	b.PairedMerchantID = &fid
	return nil
}

func (f *fakeProvisionStore) LiveGroupUserMembers(_ context.Context, groupID string) ([]iam.GroupMember, error) {
	f.memberLookupCalls++
	return append([]iam.GroupMember(nil), f.groupMembers[groupID]...), nil
}

func (f *fakeProvisionStore) ListUnpairedLiveMerchantIDs(_ context.Context) ([]billing.MerchantID, error) {
	var out []billing.MerchantID
	for _, m := range f.byID {
		if m.Status == merchants.StatusActive && m.Environment == billing.MerchantEnvironmentLive && m.PairedMerchantID == nil && m.PermissionGroupID != "" {
			out = append(out, m.ID)
		}
	}
	return out, nil
}

func (f *fakeProvisionStore) LockBackfill(_ context.Context) (func(), error) {
	f.lockCalls++
	return func() {}, nil
}

func (f *fakeProvisionStore) CopyDisplayName(_ context.Context, from, to billing.MerchantID) error {
	if !f.displayWritable {
		return nil
	}
	if name := strings.TrimSpace(f.displayNames[from]); name != "" {
		f.displayNames[to] = name
	}
	return nil
}

func TestProvisionMerchantAutoPairsTestBookAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()

	// 1. Provisioning a live merchant creates both live and test books paired to each other.
	live, created, err := provisionMerchantIn(ctx, store, "acme-shop", billing.MerchantEnvironmentLive, "user-alice", "")
	if err != nil {
		t.Fatalf("first provision failed: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true on first provision")
	}
	if live.Environment != billing.MerchantEnvironmentLive {
		t.Fatalf("environment = %q, want live", live.Environment)
	}
	if live.PairedMerchantID == nil {
		t.Fatalf("expected live merchant to be auto-paired with a test book")
	}

	testBook, err := store.Get(ctx, *live.PairedMerchantID)
	if err != nil {
		t.Fatalf("paired test book missing: %v", err)
	}
	if testBook.Environment != billing.MerchantEnvironmentTest || testBook.Slug != "acme-shop" {
		t.Fatalf("unexpected paired test book: %+v", testBook)
	}
	if testBook.PairedMerchantID == nil || *testBook.PairedMerchantID != live.ID {
		t.Fatalf("test book paired_merchant_id = %v, want %s", testBook.PairedMerchantID, live.ID)
	}
	if len(store.byID) != 2 {
		t.Fatalf("merchant count = %d, want 2 (live + test)", len(store.byID))
	}
	testMembers := store.groupMembers[testBook.PermissionGroupID]
	if len(testMembers) != 1 || testMembers[0].Subject.ID != "user-alice" || testMembers[0].Role != MerchantOwner {
		t.Fatalf("test group members = %+v, want user-alice as owner", testMembers)
	}

	// An existing claim skips creation admission.
	replay, createdAgain, err := provisionMerchantIn(ctx, store, "acme-shop", billing.MerchantEnvironmentLive, "user-bob", "")
	if err != nil {
		t.Fatalf("replay provision failed: %v", err)
	}
	if store.claimCalls != 1 {
		t.Fatalf("creation claims = %d, want 1", store.claimCalls)
	}
	if createdAgain {
		t.Fatalf("expected created=false on replay")
	}
	if replay.ID != live.ID {
		t.Fatalf("replay ID = %s, want %s", replay.ID, live.ID)
	}
	if replay.PairedMerchantID == nil || *replay.PairedMerchantID != testBook.ID {
		t.Fatalf("replay PairedMerchantID = %v, want %s", replay.PairedMerchantID, testBook.ID)
	}
	if len(store.byID) != 2 {
		t.Fatalf("merchant count after replay = %d, want 2", len(store.byID))
	}
}

func mustMerchantRole(t *testing.T, name string) iam.Role {
	t.Helper()
	role, ok := MerchantRole(name)
	if !ok {
		t.Fatalf("unknown merchant role %q", name)
	}
	return role
}

func TestProvisionMerchantExistingUnpairedLiveMirrorsActualOwnerNotCaller(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()
	supportRole := mustMerchantRole(t, "support")
	customBotRole := mustMerchantRole(t, "custom-bot")

	liveID := store.seed(merchants.Merchant{
		Slug:              "legacy-shop",
		Environment:       billing.MerchantEnvironmentLive,
		PermissionGroupID: "legacy-group",
	},
		iam.GroupMember{Subject: iam.UserSubject("user-alice"), Role: MerchantOwner},
		iam.GroupMember{Subject: iam.UserSubject("user-carol"), Role: supportRole},
		iam.GroupMember{Subject: iam.UserSubject("user-custom"), Role: customBotRole},
	)

	// A different user calls ProvisionMerchant on the existing slug: must NOT become owner of the test book.
	got, created, err := provisionMerchantIn(ctx, store, "legacy-shop", billing.MerchantEnvironmentLive, "user-attacker", "")
	if err != nil {
		t.Fatalf("provision existing unpaired live failed: %v", err)
	}
	if created {
		t.Fatalf("expected created=false for existing live merchant")
	}
	if got.ID != liveID || got.PairedMerchantID == nil {
		t.Fatalf("expected existing live %s to be paired, got %+v", liveID, got)
	}

	testBook, err := store.Get(ctx, *got.PairedMerchantID)
	if err != nil {
		t.Fatalf("test book missing: %v", err)
	}
	members := store.groupMembers[testBook.PermissionGroupID]
	if len(members) != 2 {
		t.Fatalf("expected 2 mirrored declared-role members (skipping custom role), got %+v", members)
	}
	if members[0].Subject.ID != "user-alice" || members[0].Role != MerchantOwner {
		t.Fatalf("members[0] = %+v, want user-alice owner", members[0])
	}
	if members[1].Subject.ID != "user-carol" || members[1].Role != supportRole {
		t.Fatalf("members[1] = %+v, want user-carol support", members[1])
	}
}

func TestProvisionMerchantTestEnvironmentDoesNotCreateLiveBook(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()

	testOnly, created, err := provisionMerchantIn(ctx, store, "sandbox-only", billing.MerchantEnvironmentTest, "user-alice", "")
	if err != nil {
		t.Fatalf("provision test-only failed: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true")
	}
	if testOnly.Environment != billing.MerchantEnvironmentTest || testOnly.PairedMerchantID != nil {
		t.Fatalf("expected unpaired test book, got %+v", testOnly)
	}
	if len(store.byID) != 1 {
		t.Fatalf("expected 1 book, got %d", len(store.byID))
	}
}

func TestEnsurePairedTestBookHandlesConcurrentTestBookCreation(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()

	liveID := store.seed(merchants.Merchant{
		Slug:              "racy-shop",
		Environment:       billing.MerchantEnvironmentLive,
		PermissionGroupID: "racy-live-group",
	})
	winnerID := billing.MerchantID(uuid.Must(uuid.NewV7()))
	store.raceWinnerOnCreate["racy-shop:test"] = &merchants.Merchant{
		ID:                winnerID,
		Slug:              "racy-shop",
		Environment:       billing.MerchantEnvironmentTest,
		Status:            merchants.StatusActive,
		PermissionGroupID: winnerID.String(),
	}

	live, err := store.Get(ctx, liveID)
	if err != nil {
		t.Fatal(err)
	}
	paired, created, err := ensurePairedTestBook(ctx, store, live, "user-alice")
	if err != nil {
		t.Fatalf("concurrent race pairing failed: %v", err)
	}
	if created {
		t.Fatalf("expected created=false when concurrent replica created the test book")
	}
	if paired.PairedMerchantID == nil || *paired.PairedMerchantID != winnerID {
		t.Fatalf("paired_merchant_id = %v, want %s", paired.PairedMerchantID, winnerID)
	}
}

func TestReconcilePairedTestBooksBackfillsExistingUnpairedAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()

	// 1. Existing unpaired live merchant (from a prior deployment) with display name + owner + admin.
	adminRole := mustMerchantRole(t, "admin")
	customReadOnlyRole := mustMerchantRole(t, "custom-readonly")
	legacyLiveID := store.seed(merchants.Merchant{
		Slug:              "acme-legacy",
		Environment:       billing.MerchantEnvironmentLive,
		PermissionGroupID: "grp-acme-legacy-live",
	},
		iam.GroupMember{Subject: iam.UserSubject("owner-1"), Role: MerchantOwner},
		iam.GroupMember{Subject: iam.UserSubject("admin-1"), Role: adminRole},
		iam.GroupMember{Subject: iam.UserSubject("key-bot"), Role: customReadOnlyRole},
	)
	store.displayNames[legacyLiveID] = "Acme Legacy"

	// 2. Existing unpaired live + unpaired test sharing the same slug: must pair without creating a 3rd book.
	unlinkedLiveID := store.seed(merchants.Merchant{
		Slug:              "unlinked",
		Environment:       billing.MerchantEnvironmentLive,
		PermissionGroupID: "grp-unlinked-live",
	})
	unlinkedTestID := store.seed(merchants.Merchant{
		Slug:              "unlinked",
		Environment:       billing.MerchantEnvironmentTest,
		PermissionGroupID: "grp-unlinked-test",
	})

	// 3. Existing already-paired live + test: untouched.
	pairedLiveID := billing.MerchantID(uuid.Must(uuid.NewV7()))
	pairedTestID := billing.MerchantID(uuid.Must(uuid.NewV7()))
	store.seed(merchants.Merchant{
		ID:                pairedLiveID,
		Slug:              "already-paired",
		Environment:       billing.MerchantEnvironmentLive,
		PairedMerchantID:  &pairedTestID,
		PermissionGroupID: pairedLiveID.String(),
	})
	store.seed(merchants.Merchant{
		ID:                pairedTestID,
		Slug:              "already-paired",
		Environment:       billing.MerchantEnvironmentTest,
		PairedMerchantID:  &pairedLiveID,
		PermissionGroupID: pairedTestID.String(),
	})

	// 4. Existing test-only merchant: untouched (never creates a live book).
	testOnlyID := store.seed(merchants.Merchant{
		Slug:              "dev-sandbox",
		Environment:       billing.MerchantEnvironmentTest,
		PermissionGroupID: "grp-dev-sandbox",
	})

	// 5. Unbound (embedded) live merchant with no permission group: skipped.
	unboundLiveID := store.seed(merchants.Merchant{
		Slug:        "embedded-only",
		Environment: billing.MerchantEnvironmentLive,
	})

	// 6. Deleted live merchant: skipped.
	deletedLiveID := store.seed(merchants.Merchant{
		Slug:              "retired-shop",
		Environment:       billing.MerchantEnvironmentLive,
		Status:            merchants.StatusDeleted,
		PermissionGroupID: "grp-retired",
	})

	// 7. Conflicting live merchant whose slug's test book is paired to another live ID: warned & skipped without failing other merchants.
	otherLiveID := billing.MerchantID(uuid.Must(uuid.NewV7()))
	conflictLiveID := store.seed(merchants.Merchant{
		Slug:              "conflict-shop",
		Environment:       billing.MerchantEnvironmentLive,
		PermissionGroupID: "grp-conflict-live",
	})
	store.seed(merchants.Merchant{
		Slug:              "conflict-shop",
		Environment:       billing.MerchantEnvironmentTest,
		PairedMerchantID:  &otherLiveID,
		PermissionGroupID: "grp-conflict-test",
	})

	count, err := reconcilePairedTestBooks(ctx, store, slog.Default())
	if err != nil {
		t.Fatalf("first reconcile failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("paired count = %d, want 2 (acme-legacy + unlinked)", count)
	}
	if store.lockCalls != 1 {
		t.Fatalf("lockCalls = %d, want 1", store.lockCalls)
	}

	// Verify acme-legacy got a newly created paired test book with mirrored members and copied display name.
	legacyLive, _ := store.Get(ctx, legacyLiveID)
	if legacyLive.PairedMerchantID == nil {
		t.Fatalf("expected acme-legacy live book to be paired")
	}
	legacyTest, err := store.Get(ctx, *legacyLive.PairedMerchantID)
	if err != nil {
		t.Fatalf("acme-legacy test book missing: %v", err)
	}
	if legacyTest.Slug != "acme-legacy" || legacyTest.Environment != billing.MerchantEnvironmentTest {
		t.Fatalf("unexpected acme-legacy test book: %+v", legacyTest)
	}
	if store.displayNames[legacyTest.ID] != "Acme Legacy" {
		t.Fatalf("acme-legacy test display name = %q, want Acme Legacy", store.displayNames[legacyTest.ID])
	}
	legacyMembers := store.groupMembers[legacyTest.PermissionGroupID]
	if len(legacyMembers) != 2 || legacyMembers[0].Subject.ID != "owner-1" || legacyMembers[1].Subject.ID != "admin-1" {
		t.Fatalf("acme-legacy test members = %+v, want [owner-1, admin-1]", legacyMembers)
	}

	// Verify unlinked live + test paired together cleanly.
	unlinkedLive, _ := store.Get(ctx, unlinkedLiveID)
	if unlinkedLive.PairedMerchantID == nil || *unlinkedLive.PairedMerchantID != unlinkedTestID {
		t.Fatalf("unlinked live paired_merchant_id = %v, want %s", unlinkedLive.PairedMerchantID, unlinkedTestID)
	}

	// Verify untouched merchants stayed untouched.
	if m, _ := store.Get(ctx, testOnlyID); m.PairedMerchantID != nil {
		t.Fatalf("test-only merchant must remain unpaired: %+v", m)
	}
	if _, err := store.GetBySlugAndEnvironment(ctx, "dev-sandbox", billing.MerchantEnvironmentLive); !errors.Is(err, billing.ErrMerchantNotFound) {
		t.Fatalf("test-only merchant must not get a live book: err=%v", err)
	}
	if m, _ := store.Get(ctx, unboundLiveID); m.PairedMerchantID != nil {
		t.Fatalf("unbound live merchant must stay unpaired: %+v", m)
	}
	if m, _ := store.Get(ctx, deletedLiveID); m.PairedMerchantID != nil {
		t.Fatalf("deleted live merchant must stay unpaired: %+v", m)
	}
	if m, _ := store.Get(ctx, conflictLiveID); m.PairedMerchantID != nil {
		t.Fatalf("conflicting live merchant must stay unpaired: %+v", m)
	}

	// Remove the conflict fixture (keeping the unbound live merchant) to verify
	// that unbound merchants do not trigger an advisory lock on subsequent boots.
	delete(store.byID, conflictLiveID)
	locksBefore := store.lockCalls
	memberLookupsBefore := store.memberLookupCalls

	count2, err := reconcilePairedTestBooks(ctx, store, slog.Default())
	if err != nil {
		t.Fatalf("second reconcile failed: %v", err)
	}
	if count2 != 0 {
		t.Fatalf("second reconcile paired = %d, want 0", count2)
	}
	if store.lockCalls != locksBefore {
		t.Fatalf("second reconcile must not acquire advisory lock when all group-bound live merchants are paired")
	}
	if store.memberLookupCalls != memberLookupsBefore {
		t.Fatalf("second reconcile must not query AuthKit group members when nothing needs backfill")
	}
}

func TestProvisionMerchantRefusesConflictingPairedTestBookBeforeCreatingLiveBook(t *testing.T) {
	ctx := context.Background()
	store := newFakeProvisionStore()

	deletedLiveID := billing.MerchantID(uuid.Must(uuid.NewV7()))
	store.seed(merchants.Merchant{
		Slug:              "wedged-shop",
		Environment:       billing.MerchantEnvironmentTest,
		PairedMerchantID:  &deletedLiveID,
		PermissionGroupID: "grp-wedged-test",
	})

	_, created, err := provisionMerchantIn(ctx, store, "wedged-shop", billing.MerchantEnvironmentLive, "user-alice", "")
	if !errors.Is(err, billing.ErrConflict) {
		t.Fatalf("expected billing.ErrConflict, got err=%v created=%v", err, created)
	}
	if created {
		t.Fatalf("expected created=false on pre-check conflict")
	}
	if _, lookupErr := store.GetBySlugAndEnvironment(ctx, "wedged-shop", billing.MerchantEnvironmentLive); !errors.Is(lookupErr, billing.ErrMerchantNotFound) {
		t.Fatalf("no live merchant row must be committed when conflicting test book exists; lookupErr=%v", lookupErr)
	}
}
