package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/network"
	netpg "github.com/open-rails/openrails/network/postgres"
)

const defaultTestDSN = "postgres://app:app_password@127.0.0.1:5434/openrails_db?sslmode=disable"

type fakeVault struct {
	mu      sync.Mutex
	removed []network.RemoveMethodRequest
	err     error
}

func (f *fakeVault) Namespace() string { return "/network/test" }

func (f *fakeVault) AuthorizeCheckout(_ context.Context, req network.AuthorizeCheckoutRequest) (network.AuthorizeCheckoutResult, error) {
	return network.AuthorizeCheckoutResult{Token: "auth_" + req.PaymentMethodID.String(), VaultNamespace: f.Namespace()}, nil
}

func (f *fakeVault) RemoveMethod(_ context.Context, req network.RemoveMethodRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.removed = append(f.removed, req)
	return nil
}

func (f *fakeVault) removedRefs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.removed))
	for i, r := range f.removed {
		out[i] = r.VaultTokenRef
	}
	return out
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t.UTC()}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t.UTC()
}

func (c *testClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func openTestEnv(t *testing.T) (*pgxpool.Pool, *netpg.Store, *fakeVault, *testClock, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = defaultTestDSN
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("postgres unavailable at %s: %v", dsn, err)
	}

	schema := "nettest_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		pool.Close()
	})

	if err := netpg.Migrate(ctx, pool, schema); err != nil {
		t.Fatalf("Migrate(%s): %v", schema, err)
	}
	// Idempotent second migrate + read-only validate.
	if err := netpg.Migrate(ctx, pool, schema); err != nil {
		t.Fatalf("Migrate idempotent(%s): %v", schema, err)
	}
	if err := netpg.Validate(ctx, pool, schema); err != nil {
		t.Fatalf("Validate(%s): %v", schema, err)
	}

	vault := &fakeVault{}
	clk := newTestClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	store, err := netpg.NewStore(pool, netpg.Options{
		Schema: schema,
		Vault:  vault,
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return pool, store, vault, clk, schema
}

func ptr(s string) *string { return &s }

func sampleAddress(line1, country string) billing.BillingAddress {
	return billing.BillingAddress{
		Line1:      ptr(line1),
		City:       ptr("San Francisco"),
		State:      ptr("CA"),
		PostalCode: ptr("94105"),
		Country:    ptr(country),
	}
}

func TestSchemaHasZeroCrossSchemaForeignKeys(t *testing.T) {
	pool, _, _, _, schema := openTestEnv(t)
	ctx := context.Background()

	var crossSchemaFKs int
	err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_constraint c
		JOIN pg_class src ON src.oid = c.conrelid
		JOIN pg_namespace src_ns ON src_ns.oid = src.relnamespace
		JOIN pg_class dst ON dst.oid = c.confrelid
		JOIN pg_namespace dst_ns ON dst_ns.oid = dst.relnamespace
		WHERE c.contype = 'f'
		  AND src_ns.nspname = $1
		  AND dst_ns.nspname <> $1
	`, schema).Scan(&crossSchemaFKs)
	if err != nil {
		t.Fatalf("query cross-schema FKs: %v", err)
	}
	if crossSchemaFKs != 0 {
		t.Fatalf("found %d cross-schema FKs from %s; expected 0", crossSchemaFKs, schema)
	}
}

func TestProfileCreationGuestClaimAndUnclaimedGuards(t *testing.T) {
	_, store, _, clk, _ := openTestEnv(t)
	ctx := context.Background()
	tenantID := uuid.New()
	issuer := "https://auth.example.test"

	// Create unclaimed guest profile (case-insensitive email deduplication).
	guest, err := store.GetOrCreateUnclaimedGuest(ctx, network.UnclaimedGuestInput{
		Issuer:   issuer,
		TenantID: tenantID,
		Email:    "Buyer@Example.com",
		FullName: "Guest Buyer",
	})
	if err != nil {
		t.Fatalf("GetOrCreateUnclaimedGuest: %v", err)
	}
	if guest.Claimed() || guest.Subject != nil || guest.ClaimedAt != nil {
		t.Fatalf("expected unclaimed guest, got %+v", guest)
	}
	if guest.Email != "buyer@example.com" {
		t.Fatalf("normalized email = %q, want buyer@example.com", guest.Email)
	}

	guest2, err := store.GetOrCreateUnclaimedGuest(ctx, network.UnclaimedGuestInput{
		Issuer:   issuer,
		TenantID: tenantID,
		Email:    "  buyer@example.com ",
	})
	if err != nil {
		t.Fatalf("GetOrCreateUnclaimedGuest idempotent: %v", err)
	}
	if guest2.ID != guest.ID {
		t.Fatalf("expected same unclaimed guest ID %s, got %s", guest.ID, guest2.ID)
	}

	// Saved addresses and saved cards MUST be refused on unclaimed profiles.
	if _, err := store.ListAddresses(ctx, guest.ID); !errors.Is(err, network.ErrProfileUnclaimed) {
		t.Fatalf("ListAddresses on unclaimed = %v, want ErrProfileUnclaimed", err)
	}
	if _, err := store.CreateAddress(ctx, guest.ID, network.CreateAddressParams{
		Label:   "Home",
		Address: sampleAddress("123 Market St", "US"),
	}); !errors.Is(err, network.ErrProfileUnclaimed) {
		t.Fatalf("CreateAddress on unclaimed = %v, want ErrProfileUnclaimed", err)
	}
	if _, err := store.SavePaymentMethod(ctx, guest.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_unclaimed",
		CardBrand:      "visa",
		CardLast4:      "4242",
	}); !errors.Is(err, network.ErrProfileUnclaimed) {
		t.Fatalf("SavePaymentMethod on unclaimed = %v, want ErrProfileUnclaimed", err)
	}

	// Unclaimed guest CAN hold merchant checkout links so claiming reveals past orders.
	merchantID := billing.MerchantID(uuid.New())
	guestLink, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  guest.ID,
		MerchantID: merchantID,
		Method:     network.LinkMethodCheckout,
	})
	if err != nil {
		t.Fatalf("EnsureLink on unclaimed guest: %v", err)
	}

	// Claim the guest profile with a verified subject.
	clk.Advance(time.Minute)
	subject := uuid.New()
	claimed, err := store.ClaimGuestProfile(ctx, network.ClaimGuestProfileInput{
		Issuer:       issuer,
		TenantID:     tenantID,
		Subject:      subject,
		Email:        "BUYER@example.com",
		TermsVersion: "2026-12-01",
	})
	if err != nil {
		t.Fatalf("ClaimGuestProfile: %v", err)
	}
	if claimed.ID != guest.ID || !claimed.Claimed() || *claimed.Subject != subject {
		t.Fatalf("unexpected claimed profile: %+v", claimed)
	}
	if claimed.TermsVersion != "2026-12-01" {
		t.Fatalf("TermsVersion = %q, want 2026-12-01", claimed.TermsVersion)
	}

	// Subsequent GetOrCreateClaimedProfile returns the claimed profile and keeps the pre-claim link.
	again, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   issuer,
		TenantID: tenantID,
		Subject:  subject,
	})
	if err != nil || again.ID != claimed.ID {
		t.Fatalf("GetOrCreateClaimedProfile after claim = %+v, %v", again, err)
	}
	links, err := store.ListActiveLinks(ctx, claimed.ID)
	if err != nil || len(links) != 1 || links[0].ID != guestLink.ID {
		t.Fatalf("expected pre-claim link preserved, got %+v, err=%v", links, err)
	}

	// Now saving an address succeeds on the claimed profile.
	if _, err := store.CreateAddress(ctx, claimed.ID, network.CreateAddressParams{
		Label:   "Home",
		Address: sampleAddress("123 Market St", "US"),
	}); err != nil {
		t.Fatalf("CreateAddress after claim: %v", err)
	}

	// UpdateProfile updates fields cleanly.
	updated, err := store.UpdateProfile(ctx, claimed.ID, network.UpdateProfileParams{
		Phone:    ptr("+14155550100"),
		FullName: ptr("Claimed Buyer"),
	})
	if err != nil {
		t.Fatalf("UpdateProfile: %v", err)
	}
	if updated.Phone != "+14155550100" || updated.FullName != "Claimed Buyer" || updated.Email != "buyer@example.com" {
		t.Fatalf("unexpected updated profile: %+v", updated)
	}
}

func TestMultiAddressCRUDDefaultsAndCap(t *testing.T) {
	_, store, _, clk, _ := openTestEnv(t)
	ctx := context.Background()

	profile, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "addr@example.com",
	})
	if err != nil {
		t.Fatalf("GetOrCreateClaimedProfile: %v", err)
	}

	// First address auto-defaults.
	a1, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
		Label:         "Home",
		RecipientName: "Alice",
		Phone:         "+14155550101",
		Address:       sampleAddress("100 First St", "us"),
	})
	if err != nil {
		t.Fatalf("CreateAddress 1: %v", err)
	}
	if *a1.Address.Country != "US" {
		t.Fatalf("country normalized = %q, want US", *a1.Address.Country)
	}
	list, err := store.ListAddresses(ctx, profile.ID)
	if err != nil {
		t.Fatalf("ListAddresses: %v", err)
	}
	if len(list.Items) != 1 || list.DefaultAddressID == nil || *list.DefaultAddressID != a1.ID {
		t.Fatalf("expected a1 as default, got %+v", list)
	}

	// Second address without SetDefault leaves a1 as default.
	clk.Advance(time.Second)
	a2, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
		Label:         "Office",
		RecipientName: "Alice Work",
		Address:       sampleAddress("200 Second St", "CA"),
	})
	if err != nil {
		t.Fatalf("CreateAddress 2: %v", err)
	}
	list, err = store.ListAddresses(ctx, profile.ID)
	if err != nil || len(list.Items) != 2 || *list.DefaultAddressID != a1.ID {
		t.Fatalf("expected a1 still default, got %+v, err=%v", list, err)
	}

	// Switch default to a2.
	if err := store.SetDefaultAddress(ctx, profile.ID, a2.ID); err != nil {
		t.Fatalf("SetDefaultAddress: %v", err)
	}
	list, err = store.ListAddresses(ctx, profile.ID)
	if err != nil || list.DefaultAddressID == nil || *list.DefaultAddressID != a2.ID {
		t.Fatalf("expected a2 as default, got %+v, err=%v", list, err)
	}

	// Update a2.
	updatedA2, err := store.UpdateAddress(ctx, profile.ID, a2.ID, network.UpdateAddressParams{
		Label: ptr("HQ"),
	})
	if err != nil || updatedA2.Label != "HQ" {
		t.Fatalf("UpdateAddress: got %+v, err=%v", updatedA2, err)
	}

	// Deleting default address a2 clears default_address_id cleanly via composite FK.
	if err := store.DeleteAddress(ctx, profile.ID, a2.ID); err != nil {
		t.Fatalf("DeleteAddress: %v", err)
	}
	list, err = store.ListAddresses(ctx, profile.ID)
	if err != nil {
		t.Fatalf("ListAddresses after delete: %v", err)
	}
	if len(list.Items) != 1 || list.Items[0].ID != a1.ID || list.DefaultAddressID != nil {
		t.Fatalf("expected a1 remaining and nil default, got %+v", list)
	}

	// Fill up to MaxAddressesPerProfile (50) and verify 51st is refused.
	for i := 2; i <= network.MaxAddressesPerProfile; i++ {
		clk.Advance(time.Millisecond)
		if _, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
			Label:   fmt.Sprintf("Addr %d", i),
			Address: sampleAddress(fmt.Sprintf("%d Test Ave", i), "US"),
		}); err != nil {
			t.Fatalf("CreateAddress %d: %v", i, err)
		}
	}
	if _, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
		Label:   "Overflow",
		Address: sampleAddress("51 Overflow Blvd", "US"),
	}); !errors.Is(err, network.ErrAddressLimitReached) {
		t.Fatalf("51st address error = %v, want ErrAddressLimitReached", err)
	}
}

func TestPaymentMethodsCRUDAndRemovalClearsSensitiveColumns(t *testing.T) {
	pool, store, _, clk, schema := openTestEnv(t)
	ctx := context.Background()

	profile, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "cards@example.com",
	})
	if err != nil {
		t.Fatalf("GetOrCreateClaimedProfile: %v", err)
	}

	// First card auto-defaults (with BillingDetails present).
	pm1, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_card_1",
		CardBrand:      "Visa",
		CardLast4:      "4242",
		CardExpMonth:   12,
		CardExpYear:    2030,
		Fingerprint:    "fp_1",
		BillingDetails: &billing.BillingDetails{
			Name:  ptr("Alice"),
			Email: ptr("cards@example.com"),
		},
		TermsVersion: "2026-12-01",
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod 1: %v", err)
	}
	if pm1.CardBrand != "visa" || pm1.Status != network.PaymentMethodStatusActive {
		t.Fatalf("unexpected pm1: %+v", pm1)
	}

	// Duplicate vault token ref in same namespace is rejected.
	if _, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_card_1",
		CardBrand:      "visa",
		CardLast4:      "4242",
	}); !errors.Is(err, network.ErrDuplicatePaymentMethod) {
		t.Fatalf("duplicate SavePaymentMethod error = %v, want ErrDuplicatePaymentMethod", err)
	}

	// Second card with nil BillingDetails satisfies CHECK ((status='removed')=(billing_details IS NULL)).
	clk.Advance(time.Second)
	pm2, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_card_2",
		CardBrand:      "mastercard",
		CardLast4:      "5555",
		CardExpMonth:   6,
		CardExpYear:    2029,
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod 2: %v", err)
	}
	if pm2.BillingDetails != nil {
		t.Fatalf("expected nil BillingDetails on pm2, got %+v", pm2.BillingDetails)
	}

	list, err := store.ListPaymentMethods(ctx, profile.ID)
	if err != nil || len(list.Items) != 2 || list.DefaultPaymentMethodID == nil || *list.DefaultPaymentMethodID != pm1.ID {
		t.Fatalf("unexpected list: %+v, err=%v", list, err)
	}

	// Switch default to pm2, then back to pm1.
	if err := store.SetDefaultPaymentMethod(ctx, profile.ID, pm2.ID); err != nil {
		t.Fatalf("SetDefaultPaymentMethod pm2: %v", err)
	}
	if err := store.SetDefaultPaymentMethod(ctx, profile.ID, pm1.ID); err != nil {
		t.Fatalf("SetDefaultPaymentMethod pm1: %v", err)
	}

	// Begin + Finish removal of pm1 clears default pointer, vault_token_ref, token_ref_hash, and billing_details.
	removing, err := store.BeginRemovePaymentMethod(ctx, profile.ID, pm1.ID)
	if err != nil || removing.Status != network.PaymentMethodStatusRemoving || removing.VaultTokenRef != "tok_card_1" {
		t.Fatalf("BeginRemovePaymentMethod: %+v, err=%v", removing, err)
	}
	if err := store.SetDefaultPaymentMethod(ctx, profile.ID, pm1.ID); !errors.Is(err, network.ErrPaymentMethodNotActive) {
		t.Fatalf("SetDefaultPaymentMethod on removing = %v, want ErrPaymentMethodNotActive", err)
	}

	removed, err := store.FinishRemovePaymentMethod(ctx, profile.ID, pm1.ID)
	if err != nil {
		t.Fatalf("FinishRemovePaymentMethod: %v", err)
	}
	if removed.Status != network.PaymentMethodStatusRemoved || removed.VaultTokenRef != "" || removed.BillingDetails != nil || removed.RemovedAt == nil {
		t.Fatalf("unexpected removed pm1: %+v", removed)
	}

	// Verify DB columns are literally SQL NULL.
	var tokenRef, tokenHash *string
	var billingRaw []byte
	if err := pool.QueryRow(ctx, `
		SELECT vault_token_ref, token_ref_hash, billing_details
		FROM `+pgx.Identifier{schema}.Sanitize()+`.payment_methods
		WHERE profile_id = $1 AND id = $2
	`, profile.ID.UUID(), pm1.ID.UUID()).Scan(&tokenRef, &tokenHash, &billingRaw); err != nil {
		t.Fatalf("query removed pm1 columns: %v", err)
	}
	if tokenRef != nil || tokenHash != nil || billingRaw != nil {
		t.Fatalf("expected NULL vault_token_ref/token_ref_hash/billing_details, got %v/%v/%v", tokenRef, tokenHash, billingRaw)
	}

	list, err = store.ListPaymentMethods(ctx, profile.ID)
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != pm2.ID || list.DefaultPaymentMethodID != nil {
		t.Fatalf("expected only pm2 and nil default, got %+v, err=%v", list, err)
	}
}

func TestCrossMerchantAndCrossProfileIsolation(t *testing.T) {
	_, store, _, _, _ := openTestEnv(t)
	ctx := context.Background()
	tenantID := uuid.New()

	profileA, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: tenantID,
		Subject:  uuid.New(),
		Email:    "a@example.com",
	})
	if err != nil {
		t.Fatalf("create profileA: %v", err)
	}
	profileB, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: tenantID,
		Subject:  uuid.New(),
		Email:    "b@example.com",
	})
	if err != nil {
		t.Fatalf("create profileB: %v", err)
	}

	merchantAlpha := billing.MerchantID(uuid.New())
	merchantBeta := billing.MerchantID(uuid.New())

	linkAlpha, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profileA.ID,
		MerchantID: merchantAlpha,
		Method:     network.LinkMethodCheckout,
	})
	if err != nil {
		t.Fatalf("EnsureLink alpha: %v", err)
	}
	linkBeta, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profileA.ID,
		MerchantID: merchantBeta,
		Method:     network.LinkMethodConnect,
	})
	if err != nil {
		t.Fatalf("EnsureLink beta: %v", err)
	}
	if linkAlpha.CustomerID == linkBeta.CustomerID {
		t.Fatalf("cross-merchant correlation leak: alphaCust == betaCust == %s", linkAlpha.CustomerID)
	}
	// Idempotent EnsureLink returns exact same link and customer ID.
	linkAlphaAgain, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profileA.ID,
		MerchantID: merchantAlpha,
		Method:     network.LinkMethodSignIn,
	})
	if err != nil || linkAlphaAgain.ID != linkAlpha.ID || linkAlphaAgain.CustomerID != linkAlpha.CustomerID {
		t.Fatalf("EnsureLink not idempotent: %+v vs %+v, err=%v", linkAlphaAgain, linkAlpha, err)
	}

	// Profile A resources must not be readable or mutable by Profile B.
	addrA, err := store.CreateAddress(ctx, profileA.ID, network.CreateAddressParams{
		Label:   "Secret Home",
		Address: sampleAddress("1 Private Way", "US"),
	})
	if err != nil {
		t.Fatalf("CreateAddress A: %v", err)
	}
	pmA, err := store.SavePaymentMethod(ctx, profileA.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_profile_a",
		CardBrand:      "visa",
		CardLast4:      "1111",
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod A: %v", err)
	}

	if _, err := store.UpdateAddress(ctx, profileB.ID, addrA.ID, network.UpdateAddressParams{Label: ptr("Hijacked")}); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B UpdateAddress A = %v, want ErrNotFound", err)
	}
	if err := store.DeleteAddress(ctx, profileB.ID, addrA.ID); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B DeleteAddress A = %v, want ErrNotFound", err)
	}
	if err := store.SetDefaultAddress(ctx, profileB.ID, addrA.ID); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B SetDefaultAddress A = %v, want ErrNotFound", err)
	}
	if _, err := store.GetPaymentMethod(ctx, profileB.ID, pmA.ID); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B GetPaymentMethod A = %v, want ErrNotFound", err)
	}
	if err := store.SetDefaultPaymentMethod(ctx, profileB.ID, pmA.ID); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B SetDefaultPaymentMethod A = %v, want ErrNotFound", err)
	}
	if _, err := store.BeginRemovePaymentMethod(ctx, profileB.ID, pmA.ID); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B BeginRemovePaymentMethod A = %v, want ErrNotFound", err)
	}
	if _, err := store.RevokeLink(ctx, profileB.ID, linkAlpha.ID, network.LinkRevokedByCustomer); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("Profile B RevokeLink A = %v, want ErrNotFound", err)
	}
}

func TestMerchantRetirementUnblocksCardRemovalAndPurge(t *testing.T) {
	_, store, vault, clk, _ := openTestEnv(t)
	ctx := context.Background()

	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())

	// Scenario 1: Single-card removal after Merchant A retires.
	p1, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "retire-card@example.com",
	})
	if err != nil {
		t.Fatalf("create p1: %v", err)
	}
	link1A, err := store.EnsureLink(ctx, network.EnsureLinkParams{ProfileID: p1.ID, MerchantID: merchantA, Method: network.LinkMethodCheckout})
	if err != nil {
		t.Fatalf("EnsureLink p1->A: %v", err)
	}
	link1B, err := store.EnsureLink(ctx, network.EnsureLinkParams{ProfileID: p1.ID, MerchantID: merchantB, Method: network.LinkMethodCheckout})
	if err != nil {
		t.Fatalf("EnsureLink p1->B: %v", err)
	}
	card1, err := store.SavePaymentMethod(ctx, p1.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_retire_card_1",
		CardBrand:      "visa",
		CardLast4:      "4242",
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod card1: %v", err)
	}
	if _, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              p1.ID,
		NetworkPaymentMethodID: card1.ID,
		MerchantID:             merchantA,
		CustomerID:             link1A.CustomerID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	}); err != nil {
		t.Fatalf("RecordProvisionedMethod card1->A: %v", err)
	}
	prov1B, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              p1.ID,
		NetworkPaymentMethodID: card1.ID,
		MerchantID:             merchantB,
		CustomerID:             link1B.CustomerID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	})
	if err != nil {
		t.Fatalf("RecordProvisionedMethod card1->B: %v", err)
	}

	// Scenario 2: Full GDPR PurgeProfile after Merchant A retires.
	p2, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "retire-purge@example.com",
		Phone:    "+14155550199",
		FullName: "Purge Me",
	})
	if err != nil {
		t.Fatalf("create p2: %v", err)
	}
	if _, err := store.CreateAddress(ctx, p2.ID, network.CreateAddressParams{
		Label:   "Home",
		Address: sampleAddress("500 Purge St", "US"),
	}); err != nil {
		t.Fatalf("CreateAddress p2: %v", err)
	}
	link2A, err := store.EnsureLink(ctx, network.EnsureLinkParams{ProfileID: p2.ID, MerchantID: merchantA, Method: network.LinkMethodCheckout})
	if err != nil {
		t.Fatalf("EnsureLink p2->A: %v", err)
	}
	link2B, err := store.EnsureLink(ctx, network.EnsureLinkParams{ProfileID: p2.ID, MerchantID: merchantB, Method: network.LinkMethodCheckout})
	if err != nil {
		t.Fatalf("EnsureLink p2->B: %v", err)
	}
	card2, err := store.SavePaymentMethod(ctx, p2.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_retire_card_2",
		CardBrand:      "mastercard",
		CardLast4:      "9999",
		BillingDetails: &billing.BillingDetails{Name: ptr("Purge Me")},
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod card2: %v", err)
	}
	if _, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              p2.ID,
		NetworkPaymentMethodID: card2.ID,
		MerchantID:             merchantA,
		CustomerID:             link2A.CustomerID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	}); err != nil {
		t.Fatalf("RecordProvisionedMethod card2->A: %v", err)
	}
	prov2B, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              p2.ID,
		NetworkPaymentMethodID: card2.ID,
		MerchantID:             merchantB,
		CustomerID:             link2B.CustomerID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	})
	if err != nil {
		t.Fatalf("RecordProvisionedMethod card2->B: %v", err)
	}

	// Retire Merchant A.
	clk.Advance(time.Minute)
	retired, err := store.HandleMerchantRetired(ctx, merchantA)
	if err != nil {
		t.Fatalf("HandleMerchantRetired: %v", err)
	}
	if retired.LinksRevoked != 2 || retired.ProvisionedMethodsMarkedRemoved != 2 {
		t.Fatalf("HandleMerchantRetired = %+v, want 2 links & 2 provisioned methods", retired)
	}

	// Verify Merchant A link is gone from active links while Merchant B stays active.
	if _, err := store.GetActiveLink(ctx, p1.ID, merchantA); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("p1->A should not be active, got %v", err)
	}
	if _, err := store.GetActiveLink(ctx, p1.ID, merchantB); err != nil {
		t.Fatalf("p1->B should remain active: %v", err)
	}

	// Remove card1: must call Merchant B ONLY and NEVER touch retired Merchant A!
	var card1Targets []billing.MerchantID
	if _, err := store.RemovePaymentMethod(ctx, p1.ID, card1.ID, func(_ context.Context, pm network.ProvisionedMethod) error {
		if pm.MerchantID == merchantA {
			return errors.New("ErrMerchantUnresolved: retired merchant A must never be called")
		}
		card1Targets = append(card1Targets, pm.MerchantID)
		return nil
	}); err != nil {
		t.Fatalf("RemovePaymentMethod after merchant retirement failed: %v", err)
	}
	if len(card1Targets) != 1 || card1Targets[0] != prov1B.MerchantID {
		t.Fatalf("card1 remove targets = %v, want [%s]", card1Targets, prov1B.MerchantID)
	}

	// PurgeProfile p2: must call Merchant B ONLY, delete address, revoke p2->B link, remove vault token, scrub PII!
	deletedAt := clk.Advance(time.Minute)
	var purgeTargets []billing.MerchantID
	if err := store.PurgeProfile(ctx, p2.ID, deletedAt, func(_ context.Context, pm network.ProvisionedMethod) error {
		if pm.MerchantID == merchantA {
			return errors.New("ErrMerchantUnresolved: retired merchant A must never be called during PurgeProfile")
		}
		purgeTargets = append(purgeTargets, pm.MerchantID)
		return nil
	}); err != nil {
		t.Fatalf("PurgeProfile after merchant retirement failed: %v", err)
	}
	if len(purgeTargets) != 1 || purgeTargets[0] != prov2B.MerchantID {
		t.Fatalf("purge targets = %v, want [%s]", purgeTargets, prov2B.MerchantID)
	}

	// Verify vault tokens removed for both cards.
	refs := vault.removedRefs()
	if len(refs) != 2 || refs[0] != "tok_retire_card_1" || refs[1] != "tok_retire_card_2" {
		t.Fatalf("vault removed refs = %v, want [tok_retire_card_1 tok_retire_card_2]", refs)
	}

	// Verify p2 is scrubbed and deleted, links revoked, addresses deleted, card2 removed.
	gotP2, err := store.GetProfile(ctx, p2.ID)
	if err != nil {
		t.Fatalf("GetProfile p2: %v", err)
	}
	if gotP2.Status != network.ProfileStatusDeleted || gotP2.Email != "" || gotP2.Phone != "" || gotP2.FullName != "" || gotP2.DefaultAddressID != nil || gotP2.DefaultPaymentMethodID != nil {
		t.Fatalf("expected scrubbed deleted profile, got %+v", gotP2)
	}
	activeLinks, err := store.ListActiveLinks(ctx, p2.ID)
	if err != nil || len(activeLinks) != 0 {
		t.Fatalf("expected 0 active links after purge, got %+v, err=%v", activeLinks, err)
	}
	gotCard2, err := store.GetPaymentMethod(ctx, p2.ID, card2.ID)
	if err != nil || gotCard2.Status != network.PaymentMethodStatusRemoved || gotCard2.VaultTokenRef != "" || gotCard2.BillingDetails != nil {
		t.Fatalf("expected card2 removed & scrubbed, got %+v, err=%v", gotCard2, err)
	}

	// Idempotent retry of PurgeProfile succeeds cleanly without re-calling Merchant B or vault.
	if err := store.PurgeProfile(ctx, p2.ID, deletedAt, func(_ context.Context, _ network.ProvisionedMethod) error {
		return errors.New("should not be called on idempotent retry")
	}); err != nil {
		t.Fatalf("idempotent PurgeProfile retry failed: %v", err)
	}
}

func TestHandleMerchantCustomerErasedIsStrictlyMerchantScoped(t *testing.T) {
	_, store, _, _, _ := openTestEnv(t)
	ctx := context.Background()

	profile, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "erased@example.com",
	})
	if err != nil {
		t.Fatalf("create profile: %v", err)
	}

	merchantA := billing.MerchantID(uuid.New())
	merchantB := billing.MerchantID(uuid.New())
	// Intentionally supply the same CustomerID UUID on both merchants to prove
	// erasure is keyed by (merchant_id, customer_id), never bare customer_id.
	sharedCustomerUUID := billing.CustomerID(uuid.New())

	if _, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profile.ID,
		MerchantID: merchantA,
		CustomerID: sharedCustomerUUID,
		Method:     network.LinkMethodCheckout,
	}); err != nil {
		t.Fatalf("EnsureLink A: %v", err)
	}
	linkB, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profile.ID,
		MerchantID: merchantB,
		CustomerID: sharedCustomerUUID,
		Method:     network.LinkMethodCheckout,
	})
	if err != nil {
		t.Fatalf("EnsureLink B: %v", err)
	}

	card, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_erased_scope",
		CardBrand:      "visa",
		CardLast4:      "4242",
	})
	if err != nil {
		t.Fatalf("SavePaymentMethod: %v", err)
	}
	if _, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              profile.ID,
		NetworkPaymentMethodID: card.ID,
		MerchantID:             merchantA,
		CustomerID:             sharedCustomerUUID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	}); err != nil {
		t.Fatalf("RecordProvisionedMethod A: %v", err)
	}
	provB, err := store.RecordProvisionedMethod(ctx, network.ProvisionedMethod{
		ProfileID:              profile.ID,
		NetworkPaymentMethodID: card.ID,
		MerchantID:             merchantB,
		CustomerID:             sharedCustomerUUID,
		PaymentMethodID:        billing.PaymentMethodID(uuid.New()),
	})
	if err != nil {
		t.Fatalf("RecordProvisionedMethod B: %v", err)
	}

	res, err := store.HandleMerchantCustomerErased(ctx, merchantA, sharedCustomerUUID)
	if err != nil {
		t.Fatalf("HandleMerchantCustomerErased: %v", err)
	}
	if res.LinksRevoked != 1 || res.ProvisionedMethodsMarkedRemoved != 1 {
		t.Fatalf("HandleMerchantCustomerErased = %+v, want 1/1", res)
	}

	// Merchant A link revoked, Merchant B link still active.
	if _, err := store.GetActiveLink(ctx, profile.ID, merchantA); !errors.Is(err, network.ErrNotFound) {
		t.Fatalf("expected merchant A link revoked, got %v", err)
	}
	gotB, err := store.GetActiveLink(ctx, profile.ID, merchantB)
	if err != nil || gotB.ID != linkB.ID {
		t.Fatalf("expected merchant B link active, got %+v, err=%v", gotB, err)
	}

	// Only Merchant B's provisioned method remains active.
	activeProv, err := store.ListActiveProvisionedMethods(ctx, profile.ID, card.ID)
	if err != nil || len(activeProv) != 1 || activeProv[0].MerchantID != provB.MerchantID {
		t.Fatalf("active provisioned methods = %+v, err=%v, want only Merchant B", activeProv, err)
	}
}

func TestPurgeProfilePreservesNewerRowsOnLateCallback(t *testing.T) {
	_, store, vault, clk, _ := openTestEnv(t)
	ctx := context.Background()

	// T0: profile + old address + old card + old link.
	profile, err := store.GetOrCreateClaimedProfile(ctx, network.ClaimedProfileInput{
		Issuer:   "https://auth.example.test",
		TenantID: uuid.New(),
		Subject:  uuid.New(),
		Email:    "old@example.com",
		FullName: "Old Name",
	})
	if err != nil {
		t.Fatalf("create profile: %v", err)
	}
	oldAddr, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
		Label:   "Old Home",
		Address: sampleAddress("1 Old St", "US"),
	})
	if err != nil {
		t.Fatalf("oldAddr: %v", err)
	}
	oldCard, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_old_card",
		CardBrand:      "visa",
		CardLast4:      "1111",
	})
	if err != nil {
		t.Fatalf("oldCard: %v", err)
	}
	merchantOld := billing.MerchantID(uuid.New())
	if _, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profile.ID,
		MerchantID: merchantOld,
		Method:     network.LinkMethodCheckout,
	}); err != nil {
		t.Fatalf("oldLink: %v", err)
	}

	// T1: deletion timestamp emitted by upstream event.
	deletedAt := clk.Advance(time.Minute)

	// T2 (> deletedAt): newer activity happens before the late deletion callback arrives.
	clk.Advance(time.Minute)
	if _, err := store.UpdateProfile(ctx, profile.ID, network.UpdateProfileParams{
		Email:    ptr("new@example.com"),
		FullName: ptr("New Name"),
	}); err != nil {
		t.Fatalf("UpdateProfile newer: %v", err)
	}
	newAddr, err := store.CreateAddress(ctx, profile.ID, network.CreateAddressParams{
		Label:      "New Home",
		Address:    sampleAddress("2 New St", "US"),
		SetDefault: true,
	})
	if err != nil {
		t.Fatalf("newAddr: %v", err)
	}
	newCard, err := store.SavePaymentMethod(ctx, profile.ID, network.SavePaymentMethodParams{
		VaultNamespace: "/network/test",
		VaultTokenRef:  "tok_new_card",
		CardBrand:      "mastercard",
		CardLast4:      "2222",
		SetDefault:     true,
	})
	if err != nil {
		t.Fatalf("newCard: %v", err)
	}
	merchantNew := billing.MerchantID(uuid.New())
	newLink, err := store.EnsureLink(ctx, network.EnsureLinkParams{
		ProfileID:  profile.ID,
		MerchantID: merchantNew,
		Method:     network.LinkMethodSignIn,
	})
	if err != nil {
		t.Fatalf("newLink: %v", err)
	}

	// Late deletion callback for deletedAt (T1) arrives at T3.
	clk.Advance(time.Minute)
	if err := store.PurgeProfile(ctx, profile.ID, deletedAt, nil); err != nil {
		t.Fatalf("late PurgeProfile: %v", err)
	}

	// Pre-deletion rows (oldAddr, oldCard, oldLink) MUST be gone/removed/revoked,
	// while post-deletion rows (profile PII, newAddr, newCard, newLink) MUST survive!
	gotProfile, err := store.GetProfile(ctx, profile.ID)
	if err != nil {
		t.Fatalf("GetProfile: %v", err)
	}
	if gotProfile.Status != network.ProfileStatusActive || gotProfile.Email != "new@example.com" || gotProfile.FullName != "New Name" {
		t.Fatalf("newer profile state lost on late purge: %+v", gotProfile)
	}

	addrs, err := store.ListAddresses(ctx, profile.ID)
	if err != nil || len(addrs.Items) != 1 || addrs.Items[0].ID != newAddr.ID || addrs.DefaultAddressID == nil || *addrs.DefaultAddressID != newAddr.ID {
		t.Fatalf("expected only newAddr (and default) preserved, oldAddr=%s deleted; got %+v, err=%v", oldAddr.ID, addrs, err)
	}

	pms, err := store.ListPaymentMethods(ctx, profile.ID)
	if err != nil || len(pms.Items) != 1 || pms.Items[0].ID != newCard.ID || pms.DefaultPaymentMethodID == nil || *pms.DefaultPaymentMethodID != newCard.ID {
		t.Fatalf("expected only newCard (and default) preserved; got %+v, err=%v", pms, err)
	}
	gotOldCard, err := store.GetPaymentMethod(ctx, profile.ID, oldCard.ID)
	if err != nil || gotOldCard.Status != network.PaymentMethodStatusRemoved {
		t.Fatalf("expected oldCard removed, got %+v, err=%v", gotOldCard, err)
	}

	refs := vault.removedRefs()
	if len(refs) != 1 || refs[0] != "tok_old_card" {
		t.Fatalf("expected only tok_old_card removed from vault, got %v", refs)
	}

	links, err := store.ListActiveLinks(ctx, profile.ID)
	if err != nil || len(links) != 1 || links[0].ID != newLink.ID {
		t.Fatalf("expected only newLink active, got %+v, err=%v", links, err)
	}
}
