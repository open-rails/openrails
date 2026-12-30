package heldmail

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
)

func TestValidateMutationParams(t *testing.T) {
	validID := uuid.NewString()
	cust := billing.CustomerID(uuid.New())
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		params  MutationParams
		wantErr bool
	}{
		{
			name:   "explicit ids",
			params: MutationParams{IDs: []string{validID, strings.ToUpper(validID)}, By: "ops", Reason: "approved"},
		},
		{
			name:   "all with filters",
			params: MutationParams{All: true, CustomerID: cust, Category: "openrails.payment_method_failed", Since: now.Add(-time.Hour), Before: now, Limit: 25, By: "ops", Reason: "cleanup"},
		},
		{
			name:    "missing by",
			params:  MutationParams{All: true, Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "by exceeds 256 bytes",
			params:  MutationParams{All: true, By: strings.Repeat("a", 257), Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "missing reason",
			params:  MutationParams{All: true, By: "ops"},
			wantErr: true,
		},
		{
			name:    "reason exceeds 1024 bytes",
			params:  MutationParams{All: true, By: "ops", Reason: strings.Repeat("r", 1025)},
			wantErr: true,
		},
		{
			name:    "neither ids nor all",
			params:  MutationParams{By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "ids and all mutually exclusive",
			params:  MutationParams{IDs: []string{validID}, All: true, By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "filter with ids rejected",
			params:  MutationParams{IDs: []string{validID}, Category: "openrails.payment_method_failed", By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "limit with ids rejected",
			params:  MutationParams{IDs: []string{validID}, Limit: 5, By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "invalid delivery uuid",
			params:  MutationParams{IDs: []string{"not-a-uuid"}, By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "since not before before",
			params:  MutationParams{All: true, Since: now, Before: now, By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "negative limit",
			params:  MutationParams{All: true, Limit: -1, By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "invalid utf8 in by",
			params:  MutationParams{All: true, By: "ops\xff", Reason: "cleanup"},
			wantErr: true,
		},
		{
			name:    "invalid utf8 in reason",
			params:  MutationParams{All: true, By: "ops", Reason: "bad\xfe"},
			wantErr: true,
		},
		{
			name:    "invalid utf8 in category",
			params:  MutationParams{All: true, Category: "cat\xff", By: "ops", Reason: "cleanup"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateMutationParams(tc.params)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !errors.Is(err, billing.ErrInvalid) {
					t.Fatalf("error = %v, want billing.ErrInvalid", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(tc.params.IDs) == 2 && len(got.ids) != 1 {
				t.Fatalf("expected deduplicated ids len 1, got %d", len(got.ids))
			}
		})
	}

	// Batch size ceiling.
	tooMany := make([]string, outbox.MaxOperatorBatchSize+1)
	for i := range tooMany {
		tooMany[i] = uuid.NewString()
	}
	if _, err := validateMutationParams(MutationParams{IDs: tooMany, By: "ops", Reason: "bulk"}); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("expected ErrInvalid for >MaxOperatorBatchSize, got %v", err)
	}
}

func TestValidateListParams(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if _, err := validateListParams(ListParams{Limit: 101}); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("limit 101 err = %v, want ErrInvalid", err)
	}
	if _, err := validateListParams(ListParams{Limit: -1}); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("limit -1 err = %v, want ErrInvalid", err)
	}
	if _, err := validateListParams(ListParams{Since: now, Before: now.Add(-time.Second)}); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("inverted window err = %v, want ErrInvalid", err)
	}
	if _, err := validateListParams(ListParams{Category: "bad\xff"}); !errors.Is(err, billing.ErrInvalid) {
		t.Fatalf("invalid utf8 category err = %v, want ErrInvalid", err)
	}
	opts, err := validateListParams(ListParams{Category: " openrails.payment_method_failed ", Limit: 50})
	if err != nil {
		t.Fatalf("valid list params err = %v", err)
	}
	if opts.Status != outbox.StatusHeld || opts.Category != "openrails.payment_method_failed" || opts.Limit != 50 {
		t.Fatalf("unexpected opts: %+v", opts)
	}
}

func TestBuildDiscardQuery(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	since := now.Add(-time.Hour)
	before := now
	id := uuid.NewString()

	qIDs, argsIDs := buildDiscardQuery(`"billing_messages"."outbox"`, "discarded by ops: stale", now, "m_1", normalizedMutation{
		ids: []string{id},
	})
	if !strings.Contains(qIDs, "status = 'held'") || strings.Contains(qIDs, "queued") {
		t.Fatalf("ids discard query must touch only held rows:\n%s", qIDs)
	}
	if len(argsIDs) != 4 {
		t.Fatalf("ids discard args len = %d, want 4", len(argsIDs))
	}

	qAll, argsAll := buildDiscardQuery(`"billing_messages"."outbox"`, "discarded by ops: stale", now, "m_1", normalizedMutation{
		all:      true,
		userID:   uuid.NewString(),
		category: "openrails.payment_method_failed",
		since:    since,
		before:   before,
		limit:    10,
	})
	for _, want := range []string{
		"status = 'held'",
		"ORDER BY created_at ASC, id ASC",
		"LIMIT $8",
		"FOR UPDATE SKIP LOCKED",
	} {
		if !strings.Contains(qAll, want) {
			t.Fatalf("filtered discard query missing %q:\n%s", want, qAll)
		}
	}
	if strings.Contains(qAll, "queued") {
		t.Fatalf("filtered discard query must never touch queued rows:\n%s", qAll)
	}
	if len(argsAll) != 8 {
		t.Fatalf("filtered discard args len = %d, want 8", len(argsAll))
	}
}

func TestNormalizeAuditSource(t *testing.T) {
	if got := normalizeAuditSource(billing.LogSourceCLI); got != billing.LogSourceCLI {
		t.Fatalf("CLI source = %q, want cli", got)
	}
	if got := normalizeAuditSource(billing.LogSourceConsole); got != billing.LogSourceConsole {
		t.Fatalf("Console source = %q, want console", got)
	}
	for _, src := range []billing.LogSource{billing.LogSourceJob, billing.LogSourceCustomer, billing.LogSourceWebhook, billing.LogSourceAPI, ""} {
		if got := normalizeAuditSource(src); got != billing.LogSourceAPI {
			t.Fatalf("source %q normalized to %q, want api", src, got)
		}
	}
}

func TestFormatDiscardNoteUTF8Truncation(t *testing.T) {
	short := FormatDiscardNote("  alice ", " stale dry-run ")
	if short != "discarded by alice: stale dry-run" {
		t.Fatalf("FormatDiscardNote = %q", short)
	}
	// Multi-byte runes crossing the 1024-byte boundary must stay valid UTF-8.
	long := FormatDiscardNote("ops", strings.Repeat("é", 600))
	if len(long) > maxDiscardNote {
		t.Fatalf("len(long) = %d, want <= %d", len(long), maxDiscardNote)
	}
	if !utf8.ValidString(long) {
		t.Fatalf("truncated discard note is not valid UTF-8")
	}
}
