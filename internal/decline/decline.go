// Package decline is the one table for payment refusals: every rail code maps
// to one billing.DeclineReason, and this package fixes each reason's cause
// (and so its outcome) and dunning action. Nothing else in OpenRails maps a
// decline code.
package decline

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
)

// Action is the dunning decision. The zero value retries: missing evidence
// never costs a customer their subscription.
type Action string

const (
	// Retry keeps the dunning schedule.
	Retry Action = "retry"
	// FixPaymentMethod stops charging this card and waits for a new one; access
	// and the stored card are untouched, and a replaced card resumes dunning.
	FixPaymentMethod Action = "fix_payment_method"
	// NonRecoverable cancels at the rail. A confirmed stolen or fraud decline
	// schedules the stored payment method for compromised-card vault retention
	// erasure after retention.CompromisedCardRetention unless reissued or
	// approved first.
	NonRecoverable Action = "non_recoverable"
)

func (a Action) String() string {
	if a == "" {
		return string(Retry)
	}
	return string(a)
}

// StopsCharging reports whether charges against the card stop.
func (a Action) StopsCharging() bool { return a == FixPaymentMethod || a == NonRecoverable }

// Coverage says how much the table knew about a code.
type Coverage string

const (
	// Mapped: the rail's table has the code.
	Mapped Coverage = "mapped"
	// Unmapped: the rail has a table and the code is not in it. Retried by
	// doctrine, and alert-worthy.
	Unmapped Coverage = "unmapped"
	// NoCode: nothing to map (no code recorded, or a rail without a table).
	NoCode Coverage = "no_code"
)

// Result is the classifier's answer for one refusal.
type Result struct {
	Rail string
	// Code is the rail code in its canonical form (NMI: the numeric
	// response_code), or the code a response text bracketed when none came.
	Code      string
	Reason    billing.DeclineReason
	Cause     billing.DeclineCause
	Action    Action
	Transient bool
	Coverage  Coverage
	// NoReattempt: the network or issuer forbids charging this card again
	// (advice.go).
	NoReattempt bool
	// RetryAfter is the network's earliest next attempt after this decline
	// (Mastercard's MAC 24 to 30); zero for none.
	RetryAfter time.Duration
}

// Outcome is the refusal's outcome, by its cause.
func (r Result) Outcome() billing.AttemptOutcome { return r.Cause.Outcome() }

// NeedsMapping reports a code the rail's table does not know.
func (r Result) NeedsMapping() bool { return r.Coverage == Unmapped }

// Evidence is everything a rail returned about one authorization: its answer
// and the card it used.
type Evidence struct {
	Rail string
	// Code is the rail's code: NMI response_code (or its localization id),
	// Stripe decline_code, CCBill BE-nnn.
	Code string
	// FallbackCode is Stripe's error code when Code is its decline_code.
	FallbackCode string
	// AVS and CVV are NMI's avsresponse/cvvresponse letters, or Stripe's
	// address_postal_code_check/cvc_check.
	AVS, CVV string
	// Text is the gateway's response text, read when Code is generic,
	// unknown or absent (texts.go).
	Text string
	// IssuerCode and IssuerText are the issuer's raw answer: NMI's
	// processor_response_code/text (Query API), Stripe's network_decline_code.
	IssuerCode, IssuerText string
	// Advice is Stripe's advice_code; NetworkAdvice the network's advice code
	// (Mastercard's Merchant Advice Code, Stripe's network_advice_code).
	Advice, NetworkAdvice string
	// The card the PSP reports: BIN, brand, last four, and whether a network
	// token stood in for the card number.
	CardBIN, CardBrand, CardLast4 string
	NetworkToken                  bool
}

// Classify answers what a rail code means, without its response text.
func Classify(rail, code string) Result {
	return ClassifyEvidence(Evidence{Rail: rail, Code: code})
}

// ReasonFor is Classify's reason as recorded in failure_reason columns.
func ReasonFor(rail, code string) string {
	return string(Classify(rail, code).Reason)
}

// ClassifyEvidence classifies a refusal with the issuer's code, its AVS/CVV
// results and the networks' advice: the issuer's code names the cause of a
// generic decline (issued), a security code mismatch is the reason whatever
// the code said, and a postal code that did not match explains a generic
// decline. A postal code that matched is no address failure: AVS answers a
// street it was never sent as unmatched. Advice then stops a retry (advised).
func ClassifyEvidence(e Evidence) Result {
	r := lookup(e.Rail, e.Code, e.Text)
	if r.Coverage != Mapped && strings.TrimSpace(e.FallbackCode) != "" {
		if fb := lookup(e.Rail, e.FallbackCode, e.Text); fb.Coverage == Mapped {
			r = fb
		}
	}
	r = r.issued(e.IssuerCode)
	if !r.Reason.FraudSignal() {
		generic := r.Reason == billing.DeclineGeneric || r.Reason == billing.DeclineDoNotHonor || r.Reason == billing.DeclineIncorrectNumber || r.Coverage != Mapped
		switch {
		case cvvMismatch(r.Rail, e.CVV):
			r = r.with(billing.DeclineIncorrectCVC)
		case generic && zipMismatch(r.Rail, e.AVS):
			r = r.with(billing.DeclineIncorrectZip)
		}
	}
	return r.advised(e)
}

func (r Result) with(reason billing.DeclineReason) Result {
	spec := reasons[reason]
	r.Reason, r.Cause, r.Action, r.Transient = reason, spec.cause, spec.action, spec.transient
	return r
}

// lookup reads the code, and the response text when the code is generic,
// unknown or absent: a bracketed code in the text counts as the code, else
// the rail's text table names the reason. A specific code always wins.
func lookup(rail, code, text string) Result {
	r := Result{Rail: strings.ToLower(strings.TrimSpace(rail)), Code: strings.TrimSpace(code)}
	table, ok := rails[r.Rail]
	if !ok {
		r.Coverage = NoCode
		return r.with(billing.DeclineUnknown)
	}
	if r.Code != "" {
		r.Code = table.canonical(r.Code)
	}
	reason, found := table.codes[r.Code]
	if found && !table.generic[r.Code] {
		r.Coverage = Mapped
		return r.with(reason)
	}
	if byText, bracket, ok := table.byText(text); ok {
		if r.Code == "" {
			r.Code = bracket
		}
		r.Coverage = Mapped
		return r.with(byText)
	}
	switch {
	case found:
		r.Coverage = Mapped
		return r.with(reason)
	case r.Code == "":
		r.Coverage = NoCode
	default:
		r.Coverage = Unmapped
	}
	return r.with(billing.DeclineUnknown)
}

// byText is the reason a response text names: its bracketed code's, when
// that code is specific, else its text rule's.
func (t railTable) byText(text string) (reason billing.DeclineReason, bracket string, ok bool) {
	if len(t.texts) == 0 || strings.TrimSpace(text) == "" {
		return "", "", false
	}
	normalized, bracket := normalizeText(text)
	if bracket != "" {
		bracket = t.canonical(bracket)
		if reason, found := t.codes[bracket]; found && !t.generic[bracket] {
			return reason, bracket, true
		}
	}
	reason, ok = textReason(t.texts, normalized)
	return reason, bracket, ok
}

// AlertUnmapped logs the one loud line for a code no table knows. An unmapped
// code is retried like an ordinary decline, so nothing downstream looks wrong;
// this line is the only place the gap is visible.
func AlertUnmapped(ctx context.Context, logger *slog.Logger, r Result) {
	if !r.NeedsMapping() {
		return
	}
	logger.ErrorContext(ctx, "UNMAPPED decline code: retried by doctrine. Map it in internal/decline", "rail", r.Rail, "failure_code", r.Code)
}
