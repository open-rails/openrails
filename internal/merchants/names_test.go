package merchants

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPlanRename(t *testing.T) {
	liveUUID := uuid.Must(uuid.NewV7())
	testUUID := uuid.Must(uuid.NewV7())
	otherLiveUUID := uuid.Must(uuid.NewV7())
	liveID := billing.MerchantID(liveUUID)
	testID := billing.MerchantID(testUUID)
	otherLiveID := billing.MerchantID(otherLiveUUID)

	t.Run("missing target returns ErrMerchantNotFound", func(t *testing.T) {
		_, _, err := planRename(testID, "next", nil, false, nil, true)
		if !errors.Is(err, billing.ErrMerchantNotFound) {
			t.Fatalf("err = %v, want ErrMerchantNotFound", err)
		}
	})

	t.Run("paired rename always updates live before test", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: testUUID, Slug: "old", Environment: "test", PairedMerchantID: &liveUUID},
			{ID: liveUUID, Slug: "old", Environment: "live", PairedMerchantID: &testUUID},
		}
		updates, retry, err := planRename(testID, "next", rows, true, &liveID, true)
		if err != nil || retry {
			t.Fatalf("unexpected retry=%v err=%v", retry, err)
		}
		want := []uuid.UUID{liveUUID, testUUID}
		if !slices.Equal(updates, want) {
			t.Fatalf("updates = %v, want %v (live before test)", updates, want)
		}
	})

	t.Run("TOCTOU rejects test book paired concurrently after authz check", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: testUUID, Slug: "old", Environment: "test", PairedMerchantID: &liveUUID},
			{ID: liveUUID, Slug: "old", Environment: "live", PairedMerchantID: &testUUID},
		}
		_, _, err := planRename(testID, "next", rows, true, nil, true)
		if !errors.Is(err, billing.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("TOCTOU rejects mismatched paired live id", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: testUUID, Slug: "old", Environment: "test", PairedMerchantID: &liveUUID},
		}
		_, _, err := planRename(testID, "next", rows, true, &otherLiveID, true)
		if !errors.Is(err, billing.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("missing active paired row retries once then skips soft-deleted twin for operator", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: liveUUID, Slug: "old", Environment: "live", PairedMerchantID: &testUUID},
		}
		_, retry, err := planRename(liveID, "next", rows, false, nil, true)
		if err != nil || !retry {
			t.Fatalf("first attempt retry=%v err=%v, want retry=true nil", retry, err)
		}
		updates, retry, err := planRename(liveID, "next", rows, false, nil, false)
		if err != nil || retry {
			t.Fatalf("second attempt retry=%v err=%v, want retry=false nil", retry, err)
		}
		if !slices.Equal(updates, []uuid.UUID{liveUUID}) {
			t.Fatalf("updates = %v, want only active live row %s", updates, liveUUID)
		}
	})

	t.Run("checked test-book rename refuses if paired live row was soft-deleted", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: testUUID, Slug: "old", Environment: "test", PairedMerchantID: &liveUUID},
		}
		_, _, err := planRename(testID, "next", rows, true, &liveID, false)
		if !errors.Is(err, billing.ErrConflict) {
			t.Fatalf("err = %v, want ErrConflict", err)
		}
	})

	t.Run("unchanged slug produces no updates", func(t *testing.T) {
		rows := []gen.LockMerchantPairForRenameRow{
			{ID: liveUUID, Slug: "same", Environment: "live", PairedMerchantID: &testUUID},
			{ID: testUUID, Slug: "same", Environment: "test", PairedMerchantID: &liveUUID},
		}
		updates, retry, err := planRename(liveID, "same", rows, false, nil, true)
		if err != nil || retry || len(updates) != 0 {
			t.Fatalf("updates=%v retry=%v err=%v, want empty nil", updates, retry, err)
		}
	})
}
