package billing

import "testing"

func TestInsufficientCreditsErrorType(t *testing.T) {
	info, ok := LookupErrorCode(CodeInsufficientCredits)
	if !ok {
		t.Fatalf("CodeInsufficientCredits is not registered")
	}
	if info.Status != 402 {
		t.Fatalf("status = %d, want 402", info.Status)
	}
	if info.Type != ErrorTypeInvalidRequest {
		t.Fatalf("type = %q, want %q (not %q)", info.Type, ErrorTypeInvalidRequest, ErrorTypeCard)
	}
}
