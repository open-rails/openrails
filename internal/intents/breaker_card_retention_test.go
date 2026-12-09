package intents

import (
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
)

func TestWriteSpendSeparatesCardRetentionFromActions(t *testing.T) {
	mid := uuid.New()
	retActor := "openrails:automation|" + destructive.RetentionSource
	purgeActor := "openrails:automation|merchant_purge"
	staffActor := "staff:operator"

	retAction := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: mid,
		IntentType: TypeMethodDelete,
		Origin:     string(OriginSystem),
		Actor:      &retActor,
	}
	if got := writeSpend(retAction).Class; got != destructive.CardRetention {
		t.Fatalf("retention method_delete class = %q, want %q", got, destructive.CardRetention)
	}

	purgeAction := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: mid,
		IntentType: TypeMethodDelete,
		Origin:     string(OriginSystem),
		Actor:      &purgeActor,
	}
	if got := writeSpend(purgeAction).Class; got != destructive.CardRetention {
		t.Fatalf("purge method_delete class = %q, want %q", got, destructive.CardRetention)
	}

	staffDelete := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: mid,
		IntentType: TypeMethodDelete,
		Origin:     string(OriginAdmin),
		Actor:      &staffActor,
	}
	if got := writeSpend(staffDelete).Class; got != destructive.Actions {
		t.Fatalf("staff method_delete class = %q, want %q", got, destructive.Actions)
	}

	cancelAction := gen.BillingAction{
		ID:         uuid.New(),
		MerchantID: mid,
		IntentType: TypeProviderCancel,
		Origin:     string(OriginSystem),
	}
	if got := writeSpend(cancelAction).Class; got != destructive.Actions {
		t.Fatalf("provider_cancel class = %q, want %q", got, destructive.Actions)
	}
}
