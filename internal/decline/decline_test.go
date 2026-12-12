package decline

import (
	"slices"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
)

// Every reason a table produces has its cause and action, and is one the
// billing package lists.
func TestEveryMappedReasonHasAPolicy(t *testing.T) {
	listed := billing.DeclineReasons()
	check := func(source string, reason billing.DeclineReason) {
		t.Helper()
		spec, ok := reasons[reason]
		if !ok || spec.cause == "" {
			t.Errorf("%s maps to %q, which has no cause", source, reason)
		}
		if !slices.Contains(billing.DeclineCauses(), spec.cause) {
			t.Errorf("%q has cause %q, not a billing.DeclineCause", reason, spec.cause)
		}
		if !slices.Contains(listed, reason) {
			t.Errorf("%s maps to %q, which billing.DeclineReasons omits", source, reason)
		}
	}
	for rail, table := range rails {
		for code, reason := range table.codes {
			check(rail+" "+code, reason)
		}
		for _, rule := range table.texts {
			check(rail+" text "+rule.pattern, rule.reason)
		}
	}
	for code, reason := range issuerCodes {
		check("issuer "+code, reason)
	}
	for reason := range reasons {
		check("reasons", reason)
	}
}

func TestIssuerCodeRefinesOnlyUnspecificReasons(t *testing.T) {
	for _, tc := range []struct {
		code, issuer string
		reason       billing.DeclineReason
		action       Action
	}{
		{"200", "51", billing.DeclineInsufficientFunds, Retry},
		{"201", "59", billing.DeclineSuspectedFraud, Retry},
		// Visa category 1: never charged again, and never terminal from an issuer code.
		{"200", "R1", billing.DeclineStopRecurring, FixPaymentMethod},
		{"200", "43", billing.DeclineStolenCard, FixPaymentMethod},
		{"202", "05", billing.DeclineInsufficientFunds, Retry},
		{"200", "", billing.DeclineGeneric, Retry},
	} {
		r := ClassifyEvidence(Evidence{Rail: "nmi", Code: tc.code, IssuerCode: tc.issuer})
		if r.Reason != tc.reason || r.Action != tc.action {
			t.Errorf("NMI %s with issuer %q: %s/%s, want %s/%s", tc.code, tc.issuer, r.Reason, r.Action, tc.reason, tc.action)
		}
	}
}

// The issuer's code is read before a postal-code mismatch explains a generic
// decline; the migration's backfill reads stored rows the same way.
func TestIssuerCodeComesBeforeTheZIPMismatch(t *testing.T) {
	for issuer, want := range map[string]billing.DeclineReason{"51": billing.DeclineInsufficientFunds, "05": billing.DeclineIncorrectZip, "": billing.DeclineIncorrectZip} {
		if r := ClassifyEvidence(Evidence{Rail: "nmi", Code: "200", IssuerCode: issuer, AVS: "N"}); r.Reason != want {
			t.Errorf("NMI 200, issuer %q, AVS N: %s, want %s", issuer, r.Reason, want)
		}
	}
}

// A CVV mismatch refines a generic or unmapped decline, but must not overwrite
// a specific gateway or issuer decline code such as 440, 222, or 202.
func TestCVVMismatchRefinesOnlyUnspecificReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ev     Evidence
		reason billing.DeclineReason
		cause  billing.DeclineCause
		action Action
	}{
		{
			name:   "NMI 440 invalid amount with CVV N",
			ev:     Evidence{Rail: "nmi", Code: "440", CVV: "N"},
			reason: billing.DeclineInvalidRequest,
			cause:  billing.DeclineCauseMerchant,
			action: Retry,
		},
		{
			name:   "NMI 222 account closed with CVV N",
			ev:     Evidence{Rail: "nmi", Code: "222", CVV: "N"},
			reason: billing.DeclineInvalidAccount,
			cause:  billing.DeclineCauseCustomer,
			action: FixPaymentMethod,
		},
		{
			name:   "NMI 202 insufficient funds with CVV N",
			ev:     Evidence{Rail: "nmi", Code: "202", CVV: "N"},
			reason: billing.DeclineInsufficientFunds,
			cause:  billing.DeclineCauseCustomer,
			action: Retry,
		},
		{
			name:   "NMI 200 refined by specific issuer 51 with CVV N",
			ev:     Evidence{Rail: "nmi", Code: "200", IssuerCode: "51", CVV: "N"},
			reason: billing.DeclineInsufficientFunds,
			cause:  billing.DeclineCauseCustomer,
			action: Retry,
		},
		{
			name:   "NMI 200 generic decline refined by CVV N",
			ev:     Evidence{Rail: "nmi", Code: "200", CVV: "N"},
			reason: billing.DeclineIncorrectCVC,
			cause:  billing.DeclineCauseCustomer,
			action: FixPaymentMethod,
		},
		{
			name:   "NMI 201 do not honor refined by CVV N",
			ev:     Evidence{Rail: "nmi", Code: "201", CVV: "N"},
			reason: billing.DeclineIncorrectCVC,
			cause:  billing.DeclineCauseCustomer,
			action: FixPaymentMethod,
		},
		{
			name:   "NMI unmapped code refined by CVV N",
			ev:     Evidence{Rail: "nmi", Code: "299", CVV: "N"},
			reason: billing.DeclineIncorrectCVC,
			cause:  billing.DeclineCauseCustomer,
			action: FixPaymentMethod,
		},
	} {
		r := ClassifyEvidence(tc.ev)
		if r.Reason != tc.reason || r.Cause != tc.cause || r.Action != tc.action {
			t.Errorf("%s: got %s/%s/%s, want %s/%s/%s", tc.name, r.Reason, r.Cause, r.Action, tc.reason, tc.cause, tc.action)
		}
	}
}

func TestCauseDecidesOutcome(t *testing.T) {
	for _, tc := range []struct {
		rail, code string
		outcome    billing.AttemptOutcome
		cause      billing.DeclineCause
	}{
		{"nmi", "202", billing.AttemptDeclined, billing.DeclineCauseCustomer},
		{"nmi", "201", billing.AttemptDeclined, billing.DeclineCauseIssuer},
		{"nmi", "253", billing.AttemptDeclined, billing.DeclineCauseFraud},
		{"nmi", "300", billing.AttemptRefused, billing.DeclineCauseMerchant},
		{"nmi", "461", billing.AttemptRefused, billing.DeclineCauseMerchant},
		{"nmi", "420", billing.AttemptError, billing.DeclineCauseProcessing},
		{"nmi", "299", billing.AttemptDeclined, billing.DeclineCauseUnknown},
		{"stripe", "highest_risk_level", billing.AttemptRefused, billing.DeclineCauseMerchant},
		{"ccbill", "BE-113", billing.AttemptDeclined, billing.DeclineCauseCustomer},
		{"solana", "insufficient_funds", billing.AttemptDeclined, billing.DeclineCauseCustomer},
	} {
		r := Classify(tc.rail, tc.code)
		if r.Outcome() != tc.outcome || r.Cause != tc.cause {
			t.Errorf("%s %s: %s/%s, want %s/%s", tc.rail, tc.code, r.Outcome(), r.Cause, tc.outcome, tc.cause)
		}
	}
}

func TestNetworkAdvice(t *testing.T) {
	for _, tc := range []struct {
		advice, network string
		reason          billing.DeclineReason
		action          Action
		after           time.Duration
	}{
		{"", "01", billing.DeclineUpdateCardholderData, FixPaymentMethod, 0},
		{"confirm_card_data", "", billing.DeclineUpdateCardholderData, FixPaymentMethod, 0},
		{"", "03", billing.DeclineGeneric, FixPaymentMethod, 0},
		{"", "40", billing.DeclineGeneric, FixPaymentMethod, 0},
		{"", "41", billing.DeclineGeneric, FixPaymentMethod, 0},
		{"", "27", billing.DeclineGeneric, Retry, 4 * 24 * time.Hour},
		{"try_again_later", "02", billing.DeclineGeneric, Retry, 0},
	} {
		r := ClassifyEvidence(Evidence{Rail: "stripe", Code: "generic_decline", Advice: tc.advice, NetworkAdvice: tc.network})
		if r.Reason != tc.reason || r.Action != tc.action || r.RetryAfter != tc.after {
			t.Errorf("advice %q/%q: %s/%s/%s, want %s/%s/%s", tc.advice, tc.network, r.Reason, r.Action, r.RetryAfter, tc.reason, tc.action, tc.after)
		}
	}
}

func TestVisaCategory(t *testing.T) {
	for code, want := range map[string]int{"04": 1, "R0": 1, "51": 2, "59": 2, "54": 3, "N7": 3, "05": 4, "": 0} {
		if got := VisaCategory(code); got != want {
			t.Errorf("VisaCategory(%q) = %d, want %d", code, got, want)
		}
	}
}

// NMI's catch-all codes are read by their response text; every row's meaning
// is the published one, and a processor's own filing of a text under an NMI
// code fixes the reason the bare text gets.
func TestNMIResponseText(t *testing.T) {
	for _, tc := range []struct {
		code, text string
		reason     billing.DeclineReason
		action     Action
		meaning    string
	}{
		{"200", "Issuer Declined MCC", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "the issuer blocks the merchant's category: this card never pays this merchant, another card may; filed [204]"},
		{"200", "[204] Issuer Declined MCC", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "the bracketed code is the code"},
		{"200", "Blocked, first used", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "ISO 78, a card not yet activated; filed [204]"},
		{"", "[204] Blocked, first used", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "a text with no code is read by its bracket"},
		{"200", "Transaction not permitted by issuer", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "ISO 57; filed [204]"},
		{"200", "Transaction not permitted by acquirer", billing.DeclineMerchantConfig, Retry, "ISO 58, not permitted to this terminal: the merchant's account"},
		{"200", "Transaction not permitted by processor", billing.DeclineMerchantConfig, Retry, "the merchant's processor refuses it"},
		{"300", "The cc payment type [Discover] and/or currency [USD] is not accepted REFID:3154845261", billing.DeclineBrandNotAccepted, FixPaymentMethod, "the merchant's account does not take this brand"},
		{"300", "Invalid Credit Card Number REFID:3154845261", billing.DeclineIncorrectNumber, FixPaymentMethod, "the gateway's own number check; filed [220]"},
		{"200", "Invalid card number", billing.DeclineIncorrectNumber, FixPaymentMethod, "ISO 14"},
		{"200", "Pick up card - NF", billing.DeclinePickupCard, FixPaymentMethod, "pick up, no fraud: wait for a new card; filed [250]"},
		{"200", "Pick up card - L", billing.DeclineLostCard, FixPaymentMethod, "lost: wait for the reissue; filed [251]"},
		{"200", "Pick up card - S", billing.DeclineStolenCard, NonRecoverable, "stolen; filed [252]"},
		{"200", "Pick up card - SF", billing.DeclineFraudulent, NonRecoverable, "suspected fraud, which the processor files [253] with fraud"},
		{"200", "Pick up card - F", billing.DeclineFraudulent, NonRecoverable, "fraud; filed [253]"},
		{"200", "[253] Pick up card - SF", billing.DeclineFraudulent, NonRecoverable, "the bracketed code is the code"},
		{"200", "Non-recoverable error - [253] Pick up card - SF", billing.DeclineFraudulent, NonRecoverable, "a prefixed bracket is the code"},
		{"200", "Daily threshold exceeded", billing.DeclineOverLimit, Retry, "ISO 61 or 65, a limit that resets"},
		{"200", "Exceeds withdrawal limit", billing.DeclineOverLimit, Retry, "ISO 61; filed [203]"},
		{"200", "Activity limit exceeded", billing.DeclineOverLimit, Retry, "ISO 65"},
		{"200", "Pin tries exceeded", billing.DeclineOverLimit, Retry, "ISO 75, Visa category 2; filed [203]"},
		{"200", "Insufficient funds", billing.DeclineInsufficientFunds, Retry, "ISO 51"},
		{"200", "Do Not Honor", billing.DeclineDoNotHonor, Retry, "ISO 05, the issuer's discretion"},
		{"200", "Non-recoverable error - [201] Do Not Honor", billing.DeclineDoNotHonor, Retry, "the prefix is a label, the code retries"},
		{"200", "Expired card", billing.DeclineExpiredCard, FixPaymentMethod, "ISO 54; filed [223]"},
		{"200", "Account Closed", billing.DeclineInvalidAccount, FixPaymentMethod, "filed [222]"},
		{"200", "No account", billing.DeclineInvalidAccount, FixPaymentMethod, "ISO 52 or 53"},
		{"200", "No such issuer", billing.DeclineNoSuchIssuer, FixPaymentMethod, "ISO 15"},
		{"200", "CVV2 Mismatch", billing.DeclineIncorrectCVC, FixPaymentMethod, "ISO N7; filed [225]"},
		{"200", "Customer requested stop of all recurring payments", billing.DeclineStopRecurring, NonRecoverable, "ISO R1; filed [261]"},
		{"200", "Declined - Contact card issuer", billing.DeclineCallIssuer, Retry, "filed [240]"},
		{"200", "Security violation", billing.DeclineSecurityViolation, Retry, "ISO 63"},
		{"200", "Re-enter transaction", billing.DeclineTryAgainLater, Retry, "ISO 19"},
		{"200", "Invalid transaction", billing.DeclineInvalidRequest, Retry, "filed [441]"},
		{"200", "Invalid amount", billing.DeclineInvalidRequest, Retry, "ISO 13; filed [440]"},
		{"200", "Invalid merchant ID", billing.DeclineMerchantConfig, Retry, "ISO 03"},
		{"300", "Duplicate transaction REFID:3154845261", billing.DeclineDuplicateTransaction, Retry, "the gateway's duplicate check"},
		{"260", "Issuer Declined MCC<br>REFID:3154845261", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "markup after the text is not the text"},
		{"", "Issuer Declined MCC", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "no code: the text is all there is"},
		{"299", "Issuer Declined MCC", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "an unknown code reads its text"},
		{"200", "Issuer Declined", billing.DeclineGeneric, Retry, "no more than the code says"},
		{"200", "DECLINE", billing.DeclineGeneric, Retry, "no more than the code says"},
		{"200", "A card security code has never been passed for this account REFID:3154845261", billing.DeclineGeneric, Retry, "a gateway rule the table does not name"},
		{"202", "Issuer Declined MCC", billing.DeclineInsufficientFunds, Retry, "a specific code always wins"},
		{"223", "[253] Pick up card - SF", billing.DeclineExpiredCard, FixPaymentMethod, "a specific code wins over the bracket"},
		{"440", "[440] Re-enter transaction", billing.DeclineInvalidRequest, Retry, "a specific code wins over the text"},
		{"300", "[300] Issuer Declined MCC", billing.DeclineTransactionNotAllowed, FixPaymentMethod, "a generic bracket defers to the text"},
	} {
		r := ClassifyEvidence(Evidence{Rail: "nmi", Code: tc.code, Text: tc.text})
		if r.Reason != tc.reason || r.Action != tc.action || r.Coverage != Mapped {
			t.Errorf("NMI %q %q (%s): %s/%s/%s, want %s/%s", tc.code, tc.text, tc.meaning, r.Reason, r.Action, r.Coverage, tc.reason, tc.action)
		}
	}
	if r := ClassifyEvidence(Evidence{Rail: "nmi", Text: "[253] Pick up card - SF"}); r.Code != "253" {
		t.Errorf("a bracket with no code is the code: %q", r.Code)
	}
	if r := ClassifyEvidence(Evidence{Rail: "nmi", Code: "200", Text: "[253] Pick up card - SF"}); r.Code != "200" {
		t.Errorf("NMI's own code is kept: %q", r.Code)
	}
	for _, text := range []string{"cancellation", "Admin", "Expired CCBill", "Cancelled by the user during a probationary membership", "Failed rebill", "Expiration Date: 05/25/20"} {
		if r := ClassifyEvidence(Evidence{Rail: "nmi", Text: text}); r.Coverage != NoCode || r.Reason != billing.DeclineUnknown {
			t.Errorf("bookkeeping %q is no decline text: %s/%s", text, r.Reason, r.Coverage)
		}
	}
	// The issuer's code still refines a text that names no cause, and still
	// forbids a reattempt.
	if r := ClassifyEvidence(Evidence{Rail: "nmi", Code: "200", Text: "Do Not Honor", IssuerCode: "51"}); r.Reason != billing.DeclineInsufficientFunds {
		t.Errorf("issuer 51 behind Do Not Honor: %s", r.Reason)
	}
	if r := ClassifyEvidence(Evidence{Rail: "nmi", Code: "200", Text: "Insufficient funds", IssuerCode: "43"}); r.Action != FixPaymentMethod || !r.NoReattempt {
		t.Errorf("issuer 43 behind Insufficient funds: %s noReattempt=%v", r.Action, r.NoReattempt)
	}
}

// No text rule is shadowed by an earlier one, and each is normalized.
func TestNMITextRules(t *testing.T) {
	for i, rule := range nmiTexts {
		if got, _ := textReason(nmiTexts[:i], rule.pattern); got != "" {
			t.Errorf("%q is shadowed by an earlier rule", rule.pattern)
		}
		if normalized, _ := normalizeText(rule.pattern); normalized != rule.pattern {
			t.Errorf("%q is not normalized: %q", rule.pattern, normalized)
		}
	}
}
