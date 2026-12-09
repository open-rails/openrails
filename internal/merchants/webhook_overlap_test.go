package merchants

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/secretset"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

func TestCCBillWebhookTokenRotationRingAndRevoke(t *testing.T) {
	const (
		tok1 = "ccbill-token-one-0123456789abcdef0123456"
		tok2 = "ccbill-token-two-0123456789abcdef0123456"
		tok3 = "ccbill-token-thr-0123456789abcdef0123456"
	)
	clock := clockwork.NewFakeClockAt(time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	s := (&Service{}).WithClock(clock)
	p := merchantdocs.PSP{Rail: "ccbill", AccountID: "945280", Settings: map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}, Secrets: map[string]string{"salt.0000": "s", "webhook_token": tok1}}

	// Rotate tok1 -> tok2
	rotated, err := s.applyCredentials(&p, map[string]string{"webhook_token": tok2}, "")
	require.NoError(t, err)
	require.True(t, rotated)
	require.Equal(t, tok2, p.Secrets["webhook_token"])
	require.NotNil(t, p.WebhookSecretRing)
	require.Equal(t, tok2, p.WebhookSecretRing.Current.Value)
	require.Len(t, p.WebhookSecretRing.Retiring, 1)
	tok1ID := p.WebhookSecretRing.Retiring[0].ID
	require.True(t, p.WebhookSecretRing.Retiring[0].ExpiresAt.Equal(clock.Now().Add(webhookSecretOverlap)))

	// Rotate tok2 -> tok3 within 24h: BOTH tok1 and tok2 remain retiring!
	clock.Advance(2 * time.Hour)
	rotated, err = s.applyCredentials(&p, map[string]string{"webhook_token": tok3}, "")
	require.NoError(t, err)
	require.True(t, rotated)
	require.Len(t, p.WebhookSecretRing.Retiring, 2)
	tok2ID := p.WebhookSecretRing.Retiring[0].ID
	require.Equal(t, tok2, p.WebhookSecretRing.Retiring[0].Value)
	require.Equal(t, tok1, p.WebhookSecretRing.Retiring[1].Value)

	// Revoking current returns 400 invalid_param.
	_, err = s.applyCredentials(&p, nil, p.WebhookSecretRing.Current.ID)
	var ae *apperr.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusBadRequest, ae.Status)
	require.Equal(t, "revoke_webhook_secret_id", ae.Param)

	// Revoking unknown ID returns 404 resource_not_found.
	_, err = s.applyCredentials(&p, nil, "sec_does_not_exist")
	ae = nil
	require.ErrorAs(t, err, &ae)
	require.Equal(t, http.StatusNotFound, ae.Status)
	require.Equal(t, billing.CodeResourceNotFound, ae.Code)
	require.Equal(t, "revoke_webhook_secret_id", ae.Param)

	// Revoking tok2 removes ONLY tok2; tok3 (current) and tok1 (retiring) stay valid.
	rotated, err = s.applyCredentials(&p, nil, tok2ID)
	require.NoError(t, err)
	require.False(t, rotated)
	require.Len(t, p.WebhookSecretRing.Retiring, 1)
	require.Equal(t, tok1ID, p.WebhookSecretRing.Retiring[0].ID)
	_, ok := p.WebhookSecretRing.Verify(tok2, clock.Now())
	require.False(t, ok)
	_, ok = p.WebhookSecretRing.Verify(tok1, clock.Now())
	require.True(t, ok)
	_, ok = p.WebhookSecretRing.Verify(tok3, clock.Now())
	require.True(t, ok)

	// Revoking tok1 empties Retiring while keeping Current intact.
	_, err = s.applyCredentials(&p, nil, tok1ID)
	require.NoError(t, err)
	require.Empty(t, p.WebhookSecretRing.Retiring)
	require.Equal(t, tok3, p.WebhookSecretRing.Current.Value)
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

func TestWebhookSigningSecretRotationRing(t *testing.T) {
	cases := []struct {
		rail    string
		first   string
		second  string
		third   string
		other   string
		otherV  string
		otherV2 string
	}{
		{
			rail:    "nmi",
			first:   "nmi_whsec_v1",
			second:  "nmi_whsec_v2",
			third:   "nmi_whsec_v3",
			other:   "security_key",
			otherV:  "sec_1",
			otherV2: "sec_2",
		},
		{
			rail:    "stripe",
			first:   "whsec_stripe_v1",
			second:  "whsec_stripe_v2",
			third:   "whsec_stripe_v3",
			other:   "secret_key",
			otherV:  "sk_test_1",
			otherV2: "sk_test_2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.rail, func(t *testing.T) {
			clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 6, 10, 0, 0, 123456789, time.UTC))
			s := (&Service{}).WithClock(clock)

			// Initial write sets current without creating any retiring entries, and trims values.
			p := merchantdocs.PSP{Rail: tc.rail, AccountID: "acct_1", Secrets: map[string]string{tc.other: tc.otherV}}
			rotated, err := s.applyCredentials(&p, map[string]string{"webhook_signing_secret": "  " + tc.first + "  ", tc.other: "   "}, "")
			require.NoError(t, err)
			require.False(t, rotated)
			require.Equal(t, tc.first, p.Secrets["webhook_signing_secret"])
			require.Equal(t, tc.otherV, p.Secrets[tc.other])
			require.NotNil(t, p.WebhookSecretRing)
			require.Equal(t, tc.first, p.WebhookSecretRing.Current.Value)
			require.Empty(t, p.WebhookSecretRing.Retiring)

			// First rotation (A -> B) demotes A -> retiring with 24h expiry truncated to microsecond.
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": " " + tc.second + " "}, "")
			require.NoError(t, err)
			require.True(t, rotated)
			wantFirstExpiry := clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
			require.Equal(t, tc.second, p.Secrets["webhook_signing_secret"])
			require.Len(t, p.WebhookSecretRing.Retiring, 1)
			require.Equal(t, tc.first, p.WebhookSecretRing.Retiring[0].Value)
			require.True(t, p.WebhookSecretRing.Retiring[0].ExpiresAt.Equal(wantFirstExpiry))

			// Idempotent write with the same current secret must NOT rotate or move retiring expiry.
			clock.Advance(2 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": tc.second}, "")
			require.NoError(t, err)
			require.False(t, rotated)
			require.Len(t, p.WebhookSecretRing.Retiring, 1)
			require.Equal(t, tc.first, p.WebhookSecretRing.Retiring[0].Value)
			require.True(t, p.WebhookSecretRing.Retiring[0].ExpiresAt.Equal(wantFirstExpiry))

			// Second rotation (B -> C) WITHIN 24h keeps BOTH A and B valid with individual expiries!
			clock.Advance(4 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{"webhook_signing_secret": tc.third}, "")
			require.NoError(t, err)
			require.True(t, rotated)
			wantSecondExpiry := clock.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
			require.Equal(t, tc.third, p.Secrets["webhook_signing_secret"])
			require.Len(t, p.WebhookSecretRing.Retiring, 2)
			require.Equal(t, tc.second, p.WebhookSecretRing.Retiring[0].Value)
			require.True(t, p.WebhookSecretRing.Retiring[0].ExpiresAt.Equal(wantSecondExpiry))
			require.Equal(t, tc.first, p.WebhookSecretRing.Retiring[1].Value)
			require.True(t, p.WebhookSecretRing.Retiring[1].ExpiresAt.Equal(wantFirstExpiry))

			// Once A expires (18h later) while B still has 6h left, a non-rotating write prunes A only.
			clock.Advance(18 * time.Hour)
			rotated, err = s.applyCredentials(&p, map[string]string{tc.other: " " + tc.otherV2 + " "}, "")
			require.NoError(t, err)
			require.False(t, rotated)
			require.Equal(t, tc.otherV2, p.Secrets[tc.other])
			require.Len(t, p.WebhookSecretRing.Retiring, 1)
			require.Equal(t, tc.second, p.WebhookSecretRing.Retiring[0].Value)

			// Revoking B explicitly removes B immediately.
			_, err = s.applyCredentials(&p, nil, p.WebhookSecretRing.Retiring[0].ID)
			require.NoError(t, err)
			require.Empty(t, p.WebhookSecretRing.Retiring)
			require.Equal(t, tc.third, p.WebhookSecretRing.Current.Value)
		})
	}
}

func TestWebhookRingWindowEnforcement(t *testing.T) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	s := (&Service{}).WithClock(clock)
	expiry := clock.Now().Add(24 * time.Hour)

	makeRing := func(cur, old string) *secretset.Ring {
		exp := expiry
		return &secretset.Ring{
			Current: &secretset.Entry{ID: "sec_cur", Value: cur, Hint: secretset.MaskHint(cur), CreatedAt: clock.Now()},
			Retiring: []secretset.Entry{
				{ID: "sec_old", Value: old, Hint: secretset.MaskHint(old), CreatedAt: clock.Now().Add(-time.Hour), ExpiresAt: &exp},
			},
		}
	}

	nmiScope := PSPScope{
		Rail:              "nmi",
		WebhookSecretRing: makeRing("nmi_new_1234", "nmi_old_5678"),
		secrets:           map[string]string{"webhook_signing_secret": "nmi_new_1234"},
	}
	stripeScope := PSPScope{
		Rail:              "stripe",
		AccountID:         "acct_123",
		WebhookSecretRing: makeRing("whsec_new_1234", "whsec_old_5678"),
		secrets:           map[string]string{"webhook_signing_secret": "whsec_new_1234"},
	}
	ccbillScope := PSPScope{
		Rail:              "ccbill",
		AccountID:         "945280",
		Declared:          true,
		Settings:          map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
		WebhookSecretRing: makeRing("ccbill-new-webhook-token-012345678901", "ccbill-old-webhook-token-012345678901"),
		secrets:           map[string]string{"webhook_token": "ccbill-new-webhook-token-012345678901"},
	}

	// While now < expiry, both current and retiring are active.
	require.Equal(t, []string{"nmi_new_1234", "nmi_old_5678"}, s.nmiWebhookSecrets(nmiScope).ActiveValues())
	sc := s.stripeCredentials(stripeScope)
	require.Equal(t, []string{"whsec_new_1234", "whsec_old_5678"}, sc.WebhookSigningRing.ActiveValues(sc.Now))
	ct := s.ccbillWebhookTokens(ccbillScope)
	_, ok := ct.Ring.Verify("ccbill-old-webhook-token-012345678901", ct.Now)
	require.True(t, ok)

	// Just before expiry: still open.
	clock.Advance(24*time.Hour - time.Second)
	require.Len(t, s.nmiWebhookSecrets(nmiScope).ActiveValues(), 2)
	sc = s.stripeCredentials(stripeScope)
	require.Len(t, sc.WebhookSigningRing.ActiveValues(sc.Now), 2)
	ct = s.ccbillWebhookTokens(ccbillScope)
	_, ok = ct.Ring.Verify("ccbill-old-webhook-token-012345678901", ct.Now)
	require.True(t, ok)

	// At exact expiry (now == expiry): retiring entry is strictly excluded.
	clock.Advance(time.Second)
	require.Equal(t, []string{"nmi_new_1234"}, s.nmiWebhookSecrets(nmiScope).ActiveValues())
	sc = s.stripeCredentials(stripeScope)
	require.Equal(t, []string{"whsec_new_1234"}, sc.WebhookSigningRing.ActiveValues(sc.Now))
	ct = s.ccbillWebhookTokens(ccbillScope)
	_, ok = ct.Ring.Verify("ccbill-old-webhook-token-012345678901", ct.Now)
	require.False(t, ok)
	_, ok = ct.Ring.Verify("ccbill-new-webhook-token-012345678901", ct.Now)
	require.True(t, ok)

	// Retiring entry with nil ExpiresAt is strictly excluded.
	nmiScope.WebhookSecretRing.Retiring[0].ExpiresAt = nil
	require.Equal(t, []string{"nmi_new_1234"}, s.nmiWebhookSecrets(nmiScope).ActiveValues())

	// Out-of-band deletion of primary secret clears ring.Current so it never stays active while Configured=false.
	exp := clock.Now().Add(time.Hour)
	outOfBand := merchantdocs.PSP{
		Rail:      "stripe",
		AccountID: "acct_oob",
		Secrets:   map[string]string{"secret_key": "sk_test_1"},
		WebhookSecretRing: &secretset.Ring{
			Current: &secretset.Entry{ID: "sec_stale", Value: "whsec_stale_1234", Hint: "…1234", CreatedAt: clock.Now()},
			Retiring: []secretset.Entry{
				{ID: "sec_ret", Value: "whsec_ret_5678", Hint: "…5678", CreatedAt: clock.Now(), ExpiresAt: &exp},
			},
		},
	}
	resolved := resolveWebhookRing(outOfBand, clock.Now())
	require.NotNil(t, resolved)
	require.Nil(t, resolved.Current)
	require.Len(t, resolved.Retiring, 1)

	outOfBand.WebhookSecretRing.Retiring = nil
	require.Nil(t, resolveWebhookRing(outOfBand, clock.Now()))
}

func TestRailDefinitionsExcludePreviousWebhookSecretSlots(t *testing.T) {
	defs := RailDefinitions()
	require.NotEmpty(t, defs)
	for _, d := range defs {
		for _, prev := range []string{"webhook_signing_secret_previous", "webhook_token_previous"} {
			if slices.Contains(d.CredentialKeys, prev) {
				t.Errorf("RailDefinitions(%s) must not advertise %q in CredentialKeys", d.Rail, prev)
			}
		}
	}
}

func TestPSPViewHistoryAndErrorsNeverEchoSecrets(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	expiry := now.Add(24 * time.Hour)

	makeScope := func(rail, account, key string, secrets map[string]string, curVal, prevVal string) (PSPScope, merchantdocs.PSP) {
		exp := expiry
		ring := &secretset.Ring{
			Current: &secretset.Entry{ID: "sec_cur", Value: curVal, Hint: secretset.MaskHint(curVal), CreatedAt: now},
			Retiring: []secretset.Entry{
				{ID: "sec_prev", Value: prevVal, Hint: secretset.MaskHint(prevVal), CreatedAt: now.Add(-time.Hour), ExpiresAt: &exp},
			},
		}
		scope := PSPScope{
			Rail:              rail,
			Environment:       "live",
			AccountID:         account,
			Key:               key,
			WebhookSecretRing: ring,
			secrets:           secrets,
		}
		doc := merchantdocs.PSP{
			Rail:              rail,
			Environment:       "live",
			AccountID:         account,
			Secrets:           secrets,
			WebhookSecretRing: ring,
		}
		return scope, doc
	}

	const (
		ccbillCurToken  = "super-secret-ccbill-webhook-token-current-0123"
		ccbillPrevToken = "super-secret-ccbill-webhook-token-previous-012"
	)

	nmiScope, nmiDoc := makeScope("nmi", "gw_999", "nmi-main",
		map[string]string{"security_key": "super-secret-nmi-api-key", "webhook_signing_secret": "super-secret-nmi-webhook-current"},
		"super-secret-nmi-webhook-current", "super-secret-nmi-webhook-previous")
	stripeScope, stripeDoc := makeScope("stripe", "acct_999", "stripe-main",
		map[string]string{"secret_key": "sk_live_super_secret_stripe_key", "webhook_signing_secret": "whsec_super_secret_stripe_current"},
		"whsec_super_secret_stripe_current", "whsec_super_secret_stripe_previous")
	ccbillScope, ccbillDoc := makeScope("ccbill", "945280", "ccbill-main",
		map[string]string{"salt.0000": "super-secret-ccbill-salt", "datalink_password": "super-secret-datalink-password", "webhook_token": ccbillCurToken},
		ccbillCurToken, ccbillPrevToken)
	ccbillScope.Settings = map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}
	ccbillDoc.Settings = map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}

	writeOnlySecrets := []string{
		"super-secret-nmi-api-key", "super-secret-nmi-webhook-current", "super-secret-nmi-webhook-previous",
		"sk_live_super_secret_stripe_key", "whsec_super_secret_stripe_current", "whsec_super_secret_stripe_previous",
		"super-secret-ccbill-salt", "super-secret-datalink-password",
	}
	allSecrets := append(slices.Clone(writeOnlySecrets), ccbillCurToken, ccbillPrevToken)

	for _, pair := range []struct {
		scope PSPScope
		doc   merchantdocs.PSP
	}{
		{nmiScope, nmiDoc},
		{stripeScope, stripeDoc},
		{ccbillScope, ccbillDoc},
	} {
		view := pspView(pair.scope, 0, now)
		encoded, err := json.Marshal(view)
		require.NoError(t, err)
		body := string(encoded)
		require.NotNil(t, view.WebhookSecretRing)
		require.NotNil(t, view.WebhookSecretRing.Current)
		require.Equal(t, "sec_cur", view.WebhookSecretRing.Current.ID)
		require.Len(t, view.WebhookSecretRing.Retiring, 1)
		require.Equal(t, "sec_prev", view.WebhookSecretRing.Retiring[0].ID)
		require.True(t, view.WebhookSecretRing.Retiring[0].ExpiresAt.Equal(expiry))

		if pair.scope.Rail == "ccbill" {
			// CCBill pspView still never leaks salt or datalink_password, while
			// exposing current and retiring inbound webhook URL tokens.
			for _, secret := range writeOnlySecrets {
				require.NotContains(t, body, secret, "ccbill: pspView leaked write-only secret")
			}
			require.Equal(t, ccbillCurToken, view.WebhookSecretRing.Current.Value)
			require.Equal(t, ccbillPrevToken, view.WebhookSecretRing.Retiring[0].Value)
		} else {
			// NMI and Stripe pspView must never return ANY raw secret value.
			for _, secret := range allSecrets {
				require.NotContains(t, body, secret, "%s: pspView leaked secret", pair.scope.Rail)
			}
			require.Empty(t, view.WebhookSecretRing.Current.Value)
			require.Empty(t, view.WebhookSecretRing.Retiring[0].Value)
		}

		// Config history document fields must NEVER contain any raw secret value,
		// including CCBill webhook tokens.
		hist := merchantdocs.DocumentOf(merchantdocs.PSPDoc(pair.scope.Key), pair.doc, 1)
		histBytes, err := json.Marshal(hist.Fields)
		require.NoError(t, err)
		for _, secret := range allSecrets {
			require.NotContains(t, string(histBytes), secret, "%s: history fields leaked secret", pair.scope.Rail)
		}
	}

	// CCBill fallback: when webhook_token is stored in secrets without a ring yet,
	// pspView synthesizes WebhookSecretRing.Current so the active URL is always visible.
	ccbillLegacyScope := PSPScope{
		Rail:        "ccbill",
		Environment: "live",
		AccountID:   "945280",
		Key:         "ccbill-legacy",
		CreatedAt:   now.Add(-2 * time.Hour),
		UpdatedAt:   now.Add(-time.Hour),
		Settings:    map[string]any{"subaccounts": []string{"0001"}, "default_subaccount": "0001"},
		secrets:     map[string]string{"salt.0001": "super-secret-ccbill-salt", "webhook_token": ccbillCurToken},
	}
	legacyView := pspView(ccbillLegacyScope, 0, now)
	require.NotNil(t, legacyView.WebhookSecretRing)
	require.NotNil(t, legacyView.WebhookSecretRing.Current)
	require.Equal(t, ccbillCurToken, legacyView.WebhookSecretRing.Current.Value)
	require.Equal(t, secretset.MaskHint(ccbillCurToken), legacyView.WebhookSecretRing.Current.Hint)
	require.True(t, legacyView.WebhookSecretRing.Current.CreatedAt.Equal(ccbillLegacyScope.UpdatedAt))
	require.Empty(t, legacyView.WebhookSecretRing.Retiring)

	// DuplicateAccount CCBill scope must not expose webhook_token.
	ccbillLegacyScope.DuplicateAccount = true
	require.Nil(t, pspView(ccbillLegacyScope, 0, now).WebhookSecretRing)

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
	if _, err := s.normalizeCredentials(context.Background(), "stripe", map[string]string{"webhook_signing_secret_previous": suppliedPrev}); err == nil {
		t.Fatal("expected supplied webhook_signing_secret_previous to be refused")
	} else if strings.Contains(err.Error(), suppliedPrev) {
		t.Fatalf("normalizeCredentials echoed previous secret in error: %v", err)
	}

	const leakedAsSetting = "super-secret-nmi-security-key-999"
	if err := validatePSPSettings("nmi", map[string]any{"tokenization_key": leakedAsSetting}, map[string]string{"security_key": leakedAsSetting}); err == nil {
		t.Fatal("expected credential stored as tokenization_key to be refused")
	} else if strings.Contains(err.Error(), leakedAsSetting) {
		t.Fatalf("validatePSPSettings echoed secret in error: %v", err)
	}
}

func TestCCBillAutoWebhookTokenHelpers(t *testing.T) {
	t.Run("generateCCBillWebhookToken yields distinct 40-char URL-safe tokens passing validation", func(t *testing.T) {
		tok1, err := generateCCBillWebhookToken()
		require.NoError(t, err)
		tok2, err := generateCCBillWebhookToken()
		require.NoError(t, err)
		require.Len(t, tok1, 40)
		require.Len(t, tok2, 40)
		require.NotEqual(t, tok1, tok2)
		require.NoError(t, validateCredentialValue("ccbill", "webhook_token", tok1))
		require.NoError(t, validateCredentialValue("ccbill", "webhook_token", tok2))
	})

	t.Run("ensureCCBillWebhookToken seeds Secrets and WebhookSecretRing for tokenless CCBill docs only", func(t *testing.T) {
		clock := clockwork.NewFakeClockAt(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
		s := (&Service{}).WithClock(clock)

		doc := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"},
		}
		require.NoError(t, s.ensureCCBillWebhookToken(&doc))
		tok := doc.Secrets["webhook_token"]
		require.Len(t, tok, 40)
		require.NoError(t, validateCredentialValue("ccbill", "webhook_token", tok))
		require.NotNil(t, doc.WebhookSecretRing)
		require.NotNil(t, doc.WebhookSecretRing.Current)
		require.Equal(t, tok, doc.WebhookSecretRing.Current.Value)
		require.Equal(t, secretset.MaskHint(tok), doc.WebhookSecretRing.Current.Hint)
		require.Empty(t, doc.WebhookSecretRing.Retiring)

		// Calling again preserves the existing token and ring entry ID unchanged.
		origID := doc.WebhookSecretRing.Current.ID
		require.NoError(t, s.ensureCCBillWebhookToken(&doc))
		require.Equal(t, tok, doc.Secrets["webhook_token"])
		require.Equal(t, origID, doc.WebhookSecretRing.Current.ID)

		// pspView and ccbillWebhookTokens expose and verify the auto-generated token.
		scope := PSPScope{
			Rail:              doc.Rail,
			Environment:       doc.Environment,
			AccountID:         doc.AccountID,
			Key:               "ccbill-auto",
			Declared:          true,
			Settings:          doc.Settings,
			WebhookSecretRing: resolveWebhookRing(doc, clock.Now()),
			secrets:           doc.Secrets,
		}
		view := pspView(scope, 0, clock.Now())
		require.True(t, view.Credentials["webhook_token"].Configured)
		require.NotNil(t, view.WebhookSecretRing)
		require.NotNil(t, view.WebhookSecretRing.Current)
		require.Equal(t, tok, view.WebhookSecretRing.Current.Value)
		tokens := s.ccbillWebhookTokens(scope)
		require.True(t, tokens.HasCurrent())
		_, ok := tokens.Ring.Verify(tok, tokens.Now)
		require.True(t, ok)
		_, ok = tokens.Ring.Verify("wrong-token-0123456789012345678901234567", tokens.Now)
		require.False(t, ok)

		// Non-CCBill docs are never touched.
		for _, rail := range []string{"nmi", "stripe", "solana"} {
			other := merchantdocs.PSP{Rail: rail, Environment: "test", AccountID: "acct_1"}
			require.NoError(t, s.ensureCCBillWebhookToken(&other))
			require.Nil(t, other.Secrets)
			require.Nil(t, other.WebhookSecretRing)
		}
	})

	t.Run("samePSP treats omitted CCBill webhook_token as matching an existing auto-generated token", func(t *testing.T) {
		const (
			tokA = "ccbill-auto-token-a-0123456789abcdef0123"
			tokB = "ccbill-auto-token-b-0123456789abcdef0123"
		)
		baseSettings := map[string]any{"subaccounts": []string{"0000"}, "default_subaccount": "0000"}
		existing := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
			Secrets:     map[string]string{"salt.0000": "s", "webhook_token": tokA},
		}
		incomingOmitted := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
			Secrets:     map[string]string{"salt.0000": "s"},
		}
		require.True(t, samePSP(existing, incomingOmitted))

		incomingSameExplicit := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
			Secrets:     map[string]string{"salt.0000": "s", "webhook_token": tokA},
		}
		require.True(t, samePSP(existing, incomingSameExplicit))

		incomingDifferentExplicit := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
			Secrets:     map[string]string{"salt.0000": "s", "webhook_token": tokB},
		}
		require.False(t, samePSP(existing, incomingDifferentExplicit))

		existingOnlyToken := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
			Secrets:     map[string]string{"webhook_token": tokA},
		}
		incomingNilSecrets := merchantdocs.PSP{
			Rail:        "ccbill",
			Environment: "sandbox",
			AccountID:   "945280",
			Settings:    baseSettings,
		}
		require.True(t, samePSP(existingOnlyToken, incomingNilSecrets))
	})
}
