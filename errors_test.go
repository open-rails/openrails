package openrails

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/open-rails/openrails/billing"
)

func TestErrorHelpers(t *testing.T) {
	notFound := &billing.StatusError{
		Status: http.StatusNotFound,
		ErrorDetails: billing.ErrorDetails{
			Code:    billing.CodeResourceNotFound,
			Message: "not found",
		},
	}
	wrappedNotFound := fmt.Errorf("lookup: %w", notFound)
	if !IsNotFound(notFound) || !IsNotFound(wrappedNotFound) {
		t.Fatal("IsNotFound did not match 404 StatusError")
	}
	if IsNotFound(errors.New("other")) {
		t.Fatal("IsNotFound matched unrelated error")
	}

	insufficient := &billing.StatusError{
		Status: http.StatusPaymentRequired,
		ErrorDetails: billing.ErrorDetails{
			Code:    billing.CodeInsufficientCredits,
			Message: "no credits",
		},
	}
	if !IsInsufficientCredits(insufficient) || !IsInsufficientCredits(fmt.Errorf("spend: %w", insufficient)) {
		t.Fatal("IsInsufficientCredits did not match insufficient_credits")
	}
	if IsInsufficientCredits(notFound) {
		t.Fatal("IsInsufficientCredits matched 404")
	}

	code, ok := ErrorCode(wrappedNotFound)
	if !ok || code != billing.CodeResourceNotFound {
		t.Fatalf("ErrorCode = (%q, %v), want (%q, true)", code, ok, billing.CodeResourceNotFound)
	}
	if !IsCode(wrappedNotFound, billing.CodeResourceNotFound) {
		t.Fatal("IsCode did not match expected code")
	}
	if IsCode(wrappedNotFound, billing.CodeInvalidParam) || IsCode(wrappedNotFound, "") {
		t.Fatal("IsCode matched wrong or empty code")
	}
	if _, ok := ErrorCode(errors.New("plain")); ok {
		t.Fatal("ErrorCode matched plain error")
	}
}
