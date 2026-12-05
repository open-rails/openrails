package metrics

import (
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestGroupDashboardProducts(t *testing.T) {
	if got := GroupDashboardProducts(nil); got == nil || len(got) != 0 {
		t.Fatalf("empty input = %#v, want non-nil empty slice", got)
	}
	tg := "membership"
	id1, id2, id3, id4 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	rows := []gen.ListDashboardProductsRow{
		{ID: id1, DisplayName: "Legacy", Archived: true},
		{ID: id2, DisplayName: "Silver", Archived: true, TierGroup: &tg},
		{ID: id3, DisplayName: "Gold", Archived: false, TierGroup: &tg},
		{ID: id4, DisplayName: "Add-on", Archived: false},
	}
	got := GroupDashboardProducts(rows)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	if got[0].ID != billing.ProductID(id4).String() || got[0].Name != "Add-on" || got[0].Archived {
		t.Errorf("[0] = %+v", got[0])
	}
	if got[1].ID != "tier_group:membership" || got[1].Name != "membership" || got[1].Archived {
		t.Errorf("[1] = %+v (mixed archived tier group must stay active)", got[1])
	}
	if !slices.Equal(got[1].ProductIDs, []billing.ProductID{billing.ProductID(id2), billing.ProductID(id3)}) {
		t.Errorf("[1].ProductIDs = %v", got[1].ProductIDs)
	}
	if got[2].ID != billing.ProductID(id1).String() || got[2].Name != "Legacy" || !got[2].Archived {
		t.Errorf("[2] = %+v (archived must sort after active)", got[2])
	}
}
