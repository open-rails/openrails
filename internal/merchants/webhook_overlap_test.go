package merchants

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/merchantdocs"
)

func TestCCBillWebhookTokenRotationKeepsThePreviousForTheOverlap(t *testing.T) {
	const current, next = "ccbill-current-webhook-token-0123456789", "ccbill-next-webhook-token-012345678901"
	clock := clockwork.NewFakeClockAt(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	s := (&Service{}).WithClock(clock)
	p := merchantdocs.PSP{Rail: "ccbill", Secrets: map[string]string{"salt": "s", "webhook_token": current}}
	rotated, err := s.applyCredentials(&p, map[string]string{"webhook_token": next}, false)
	if err != nil || !rotated {
		t.Fatalf("rotated=%v err=%v", rotated, err)
	}
	if p.Secrets["webhook_token"] != next || p.Secrets["webhook_token_previous"] != current {
		t.Fatalf("secrets after rotation: current %q previous %q", p.Secrets["webhook_token"], p.Secrets["webhook_token_previous"])
	}
	if got := overlapUntil(p.Settings); !got.Equal(clock.Now().Add(webhookSecretOverlap)) {
		t.Fatalf("overlap ends %s", got)
	}
	if _, err := s.applyCredentials(&p, map[string]string{"webhook_token_previous": current}, false); err == nil {
		t.Fatal("a supplied webhook_token_previous is refused")
	}
	if _, err := s.applyCredentials(&p, nil, true); err != nil || p.Secrets["webhook_token_previous"] != "" || p.Settings[WebhookOverlapExpiresKey] != nil {
		t.Fatalf("retire keeps %q, %v (err %v)", p.Secrets["webhook_token_previous"], p.Settings[WebhookOverlapExpiresKey], err)
	}
}

func TestCCBillWebhookTokenShape(t *testing.T) {
	for token, ok := range map[string]bool{
		"ccbill-current-webhook-token-0123456789": true,
		"0123456789abcdefghijABCDEFGHIJ_-":        true,
		"too-short-0123456789abcdefghijk":         false,
		"has/a/slash-0123456789abcdefghijklmn":    false,
		"has?query=0123456789abcdefghijklmnopq":   false,
	} {
		if err := validateCredentialValue("ccbill", "webhook_token", token); (err == nil) != ok {
			t.Errorf("%q: err %v, want ok=%v", token, err, ok)
		}
	}
}

func TestWebhookSigningSecretRotationOverlap(t *testing.T) {
	cases := []struct {
		rail    string
		first   string
		second  string
		third   string
		fourth  string
		other   string
		otherV  string
		otherV2 string
	}{
		{
			rail:    "nmi",
			first:   "nmi_whsec_v1",
			second:  "nmi_whsec_v2",
			third:   "nmi_whsec_v3",
			fourth:  "nmi_whsec_v4",
			other:   "security_key",
			otherV:  "sec_1",
			otherV2: "sec_2",
		},
		{
			rail:    "stripe",
			first:   "whsec_stripe_v1",
			second:  "whsec_stripe_v2",
			third:   "whsec_stripe_v3",
			fourth:  "whsec_stripe_v4",
			other:   "secret_key",
			otherV:  "sk_test_1",
			otherV2: "sk_test_2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.rail, func(t *testing.T) {
			// Non-zero subsecond clock exercises microsecond truncation and RFC3339Nano round-trip.
			clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 6, 10, 0, 0, 123456789, time.UTC))
			s := (&Service{}).WithClock(clock)

			// Initial write sets current without creating a previous secret or overlap, and trims values.
			p := merchantdocs.PSP{Rail: tc.rail, Secrets: map[string]string{tc.other: tc.otherV}}
			rotated, err := s.applyCredentials(&p, map[string]string{"webhook_signing_secret": "  " + tc.first + "  ", tc.other: "   "}, false)
			if err != nil || rotated {
				t.Fatalf("initial write: rotated=%v err=%v", rotated, err)
			}
			if p.Secrets["webhook_signing_secret"] != tc.first || p.Secrets["webhook_signing_secret_previous"] != "" || p.Secrets[tc.other] != tc.otherV {
				t.Fatalf("initial write secrets: current=%q previous=%q other=%q", p.Secrets["webhook_signing_secret"], p.Secrets["webhook_signing_secret_previous"], p.Secrets[tc.other])
			}
			if !overlapUntil(p.Settings).IsZero() {
				t.Fatalf("initial write set unexpected overlap: %v", p.Settings[WebhookOverlapExpiresKey])
			}

			// First rotation (A -> B) demotes A -> previous with a 24h overlap truncated to microsecond.
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": " " + tc.second + " "}, false)
			if err != nil || !rotated {
				t.Fatalf("first rotation: rotated=%v err=%v", rotated, err)
			}
			wantFirstExpiry := clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
			if p.Secrets["webhook_signing_secret"] != tc.second || p.Secrets["webhook_signing_secret_previous"] != tc.first {
				t.Fatalf("after first rotation: current=%q previous=%q", p.Secrets["webhook_signing_secret"], p.Secrets["webhook_signing_secret_previous"])
			}
			if got := overlapUntil(p.Settings); !got.Equal(wantFirstExpiry) {
				t.Fatalf("first overlap expiry = %s, want %s", got, wantFirstExpiry)
			}

			// Idempotent write with the same current secret must NOT rotate, clobber previous, or move expiry.
			clock.Advance(2 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": tc.second}, false)
			if err != nil || rotated {
				t.Fatalf("idempotent write: rotated=%v err=%v", rotated, err)
			}
			if p.Secrets["webhook_signing_secret"] != tc.second || p.Secrets["webhook_signing_secret_previous"] != tc.first {
				t.Fatalf("idempotent write clobbered secrets: current=%q previous=%q", p.Secrets["webhook_signing_secret"], p.Secrets["webhook_signing_secret_previous"])
			}
			if got := overlapUntil(p.Settings); !got.Equal(wantFirstExpiry) {
				t.Fatalf("idempotent write moved overlap expiry to %s, want %s", got, wantFirstExpiry)
			}

			// Second rotation (B -> C) WITHIN the 24h window replaces A with B as previous and resets the 24h TTL.
			clock.Advance(4 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": tc.third}, false)
			if err != nil || !rotated {
				t.Fatalf("second rotation: rotated=%v err=%v", rotated, err)
			}
			wantSecondExpiry := clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
			if p.Secrets["webhook_signing_secret"] != tc.third || p.Secrets["webhook_signing_secret_previous"] != tc.second {
				t.Fatalf("after second rotation: current=%q previous=%q", p.Secrets["webhook_signing_secret"], p.Secrets["webhook_signing_secret_previous"])
			}
			if got := overlapUntil(p.Settings); !got.Equal(wantSecondExpiry) {
				t.Fatalf("second overlap expiry = %s, want %s", got, wantSecondExpiry)
			}

			// Supplying webhook_signing_secret_previous directly via API is refused.
			if _, err := s.applyCredentials(&p, map[string]string{"webhook_signing_secret_previous": tc.first}, false); err == nil {
				t.Fatal("expected webhook_signing_secret_previous to be refused")
			}

			// Once the 24h overlap has expired, a subsequent non-rotating write prunes expired previous state.
			clock.Advance(24 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{tc.other: " " + tc.otherV2 + " "}, false)
			if err != nil || rotated {
				t.Fatalf("post-expiry non-rotating write: rotated=%v err=%v", rotated, err)
			}
			if p.Secrets[tc.other] != tc.otherV2 {
				t.Fatalf("other credential = %q, want %q", p.Secrets[tc.other], tc.otherV2)
			}
			if p.Secrets["webhook_signing_secret_previous"] != "" || p.Settings[WebhookOverlapExpiresKey] != nil {
				t.Fatalf("expired previous secret was not cleared: previous=%q expiry=%v", p.Secrets["webhook_signing_secret_previous"], p.Settings[WebhookOverlapExpiresKey])
			}

			// Rotating again with retire_webhook_overlap=true immediately clears any overlap.
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": tc.fourth}, true)
			if err != nil || !rotated {
				t.Fatalf("rotate+retire: rotated=%v err=%v", rotated, err)
			}
			if p.Secrets["webhook_signing_secret"] != tc.fourth || p.Secrets["webhook_signing_secret_previous"] != "" || p.Settings[WebhookOverlapExpiresKey] != nil {
				t.Fatalf("rotate+retire left unexpected state: current=%q previous=%q expiry=%v", p.Secrets["webhook_signing_secret"], p.Secrets["webhook_signing_secret_previous"], p.Settings[WebhookOverlapExpiresKey])
			}
		})
	}
}

func TestWebhookOverlapWindowEnforcement(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	s := (&Service{}).WithClock(clock)
	expiry := clock.Now().Add(24 * time.Hour)

	nmiScope := PSPScope{
		Rail:                "nmi",
		WebhookOverlapUntil: expiry,
		secrets: map[string]string{
			"webhook_signing_secret":          "nmi_new",
			"webhook_signing_secret_previous": "nmi_old",
		},
	}
	stripeScope := PSPScope{
		Rail:                "stripe",
		AccountID:           "acct_123",
		WebhookOverlapUntil: expiry,
		secrets: map[string]string{
			"webhook_signing_secret":          "whsec_new",
			"webhook_signing_secret_previous": "whsec_old",
		},
	}
	ccbillScope := PSPScope{
		Rail:                "ccbill",
		AccountID:           "945280-0000",
		Declared:            true,
		WebhookOverlapUntil: expiry,
		secrets: map[string]string{
			"webhook_token":          "ccbill-new-webhook-token-012345678901",
			"webhook_token_previous": "ccbill-old-webhook-token-012345678901",
		},
	}

	// While now < WebhookOverlapUntil, both current and previous are returned.
	nmiKeys := s.nmiWebhookSecrets(nmiScope)
	if nmiKeys.Current != "nmi_new" || nmiKeys.Previous != "nmi_old" {
		t.Fatalf("NMI during overlap: %+v", nmiKeys)
	}
	stripeCreds := s.stripeCredentials(stripeScope)
	if stripeCreds.WebhookSigningSecret != "whsec_new" || stripeCreds.WebhookSigningPrevious != "whsec_old" {
		t.Fatalf("Stripe during overlap: %+v", stripeCreds)
	}
	ccbillTokens := s.ccbillWebhookTokens(ccbillScope)
	if ccbillTokens.Current != "ccbill-new-webhook-token-012345678901" || ccbillTokens.Previous != "ccbill-old-webhook-token-012345678901" {
		t.Fatalf("CCBill during overlap: %+v", ccbillTokens)
	}

	// Just before expiry: still open.
	clock.Advance(24*time.Hour - time.Second)
	if s.nmiWebhookSecrets(nmiScope).Previous != "nmi_old" {
		t.Fatal("NMI previous should still be open before expiry")
	}
	if s.stripeCredentials(stripeScope).WebhookSigningPrevious != "whsec_old" {
		t.Fatal("Stripe previous should still be open before expiry")
	}
	if s.ccbillWebhookTokens(ccbillScope).Previous != "ccbill-old-webhook-token-012345678901" {
		t.Fatal("CCBill previous should still be open before expiry")
	}

	// At exact expiry (now == WebhookOverlapUntil): previous must be strictly omitted.
	clock.Advance(time.Second)
	if got := s.nmiWebhookSecrets(nmiScope); got.Current != "nmi_new" || got.Previous != "" {
		t.Fatalf("NMI at expiry: %+v", got)
	}
	if got := s.stripeCredentials(stripeScope); got.WebhookSigningSecret != "whsec_new" || got.WebhookSigningPrevious != "" {
		t.Fatalf("Stripe at expiry: %+v", got)
	}
	if got := s.ccbillWebhookTokens(ccbillScope); got.Current != "ccbill-new-webhook-token-012345678901" || got.Previous != "" {
		t.Fatalf("CCBill at expiry: %+v", got)
	}

	// After expiry: still strictly omitted.
	clock.Advance(time.Minute)
	if s.nmiWebhookSecrets(nmiScope).Previous != "" {
		t.Fatal("NMI previous must be empty after expiry")
	}
	if s.stripeCredentials(stripeScope).WebhookSigningPrevious != "" {
		t.Fatal("Stripe previous must be empty after expiry")
	}
	if s.ccbillWebhookTokens(ccbillScope).Previous != "" {
		t.Fatal("CCBill previous must be empty after expiry")
	}

	// Missing WebhookOverlapUntil (zero time): previous must never be returned.
	nmiScope.WebhookOverlapUntil = time.Time{}
	stripeScope.WebhookOverlapUntil = time.Time{}
	ccbillScope.WebhookOverlapUntil = time.Time{}
	if s.nmiWebhookSecrets(nmiScope).Previous != "" {
		t.Fatal("NMI previous must be ignored without WebhookOverlapUntil")
	}
	if s.stripeCredentials(stripeScope).WebhookSigningPrevious != "" {
		t.Fatal("Stripe previous must be ignored without WebhookOverlapUntil")
	}
	if s.ccbillWebhookTokens(ccbillScope).Previous != "" {
		t.Fatal("CCBill previous must be ignored without WebhookOverlapUntil")
	}
}

func TestRailDefinitionsExcludePreviousWebhookSecretSlots(t *testing.T) {
	defs := RailDefinitions()
	if len(defs) == 0 {
		t.Fatal("expected rail definitions")
	}
	for _, d := range defs {
		for _, prev := range PreviousWebhookSecretKeys {
			if slices.Contains(d.CredentialKeys, prev) {
				t.Errorf("RailDefinitions(%s) must not advertise %q in CredentialKeys", d.Rail, prev)
			}
		}
	}
}

func TestPSPViewAndErrorsNeverEchoSecrets(t *testing.T) {
	expiry := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	scopes := []PSPScope{
		{
			Rail:        "nmi",
			Environment: "live",
			AccountID:   "gw_999",
			Key:         "nmi-main",
			Settings:    map[string]any{WebhookOverlapExpiresKey: expiry.Format(time.RFC3339)},
			secrets: map[string]string{
				"security_key":                    "super-secret-nmi-api-key",
				"webhook_signing_secret":          "super-secret-nmi-webhook-current",
				"webhook_signing_secret_previous": "super-secret-nmi-webhook-previous",
			},
		},
		{
			Rail:        "stripe",
			Environment: "live",
			AccountID:   "acct_999",
			Key:         "stripe-main",
			Settings:    map[string]any{WebhookOverlapExpiresKey: expiry.Format(time.RFC3339)},
			secrets: map[string]string{
				"secret_key":                      "sk_live_super_secret_stripe_key",
				"webhook_signing_secret":          "whsec_super_secret_stripe_current",
				"webhook_signing_secret_previous": "whsec_super_secret_stripe_previous",
			},
		},
		{
			Rail:        "ccbill",
			Environment: "live",
			AccountID:   "945280-0000",
			Key:         "ccbill-main",
			Settings:    map[string]any{WebhookOverlapExpiresKey: expiry.Format(time.RFC3339)},
			secrets: map[string]string{
				"salt":                   "super-secret-ccbill-salt",
				"datalink_password":      "super-secret-datalink-password",
				"webhook_token":          "super-secret-ccbill-webhook-token-current-0123",
				"webhook_token_previous": "super-secret-ccbill-webhook-token-previous-012",
			},
		},
	}

	for _, scope := range scopes {
		view := pspView(scope, 0)
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatalf("%s: marshal pspView: %v", scope.Rail, err)
		}
		body := string(encoded)
		for _, secret := range scope.secrets {
			if strings.Contains(body, secret) {
				t.Fatalf("%s: pspView leaked secret %q in %s", scope.Rail, secret, body)
			}
		}
		if view.WebhookOverlapExpiresAt == nil || !view.WebhookOverlapExpiresAt.Equal(expiry) {
			t.Fatalf("%s: WebhookOverlapExpiresAt = %v, want %v", scope.Rail, view.WebhookOverlapExpiresAt, expiry)
		}
	}

	// UpdatePSP validation and refusal errors must never echo supplied secret values.
	s := &Service{}
	const badStripeSecret = "not-a-whsec-super-secret-value-12345"
	if _, err := s.normalizeCredentials(context.Background(), "stripe", map[string]string{"webhook_signing_secret": badStripeSecret}); err == nil {
		t.Fatal("expected invalid stripe signing secret to fail validation")
	} else if strings.Contains(err.Error(), badStripeSecret) {
		t.Fatalf("normalizeCredentials echoed secret in error: %v", err)
	}

	const badCCBillToken = "short-secret-token-value"
	if _, err := s.normalizeCredentials(context.Background(), "ccbill", map[string]string{"webhook_token": badCCBillToken}); err == nil {
		t.Fatal("expected short ccbill webhook token to fail validation")
	} else if strings.Contains(err.Error(), badCCBillToken) {
		t.Fatalf("normalizeCredentials echoed ccbill token in error: %v", err)
	}

	const suppliedPrev = "whsec_supplied_previous_should_not_echo"
	if _, err := s.applyCredentials(&merchantdocs.PSP{Rail: "stripe"}, map[string]string{"webhook_signing_secret_previous": suppliedPrev}, false); err == nil {
		t.Fatal("expected supplied webhook_signing_secret_previous to be refused")
	} else if strings.Contains(err.Error(), suppliedPrev) {
		t.Fatalf("applyCredentials echoed previous secret in error: %v", err)
	}

	const leakedAsSetting = "super-secret-nmi-security-key-999"
	if err := validatePSPSettings("nmi", map[string]any{"tokenization_key": leakedAsSetting}, map[string]string{"security_key": leakedAsSetting}); err == nil {
		t.Fatal("expected credential stored as tokenization_key to be refused")
	} else if strings.Contains(err.Error(), leakedAsSetting) {
		t.Fatalf("validatePSPSettings echoed secret in error: %v", err)
	}
}
