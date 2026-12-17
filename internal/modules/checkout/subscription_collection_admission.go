package checkout

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingauth"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/payments/charge"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/psphealth"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// ErrEngineCollectionNotDue is a due-pass admission that found, under the
// subscription lock, that another writer (a concurrent pass on another
// replica, a member retry, a cancel) already settled the obligation it read.
var ErrEngineCollectionNotDue = fmt.Errorf("%w: engine subscription is not due", intents.ErrRebillNotRetryable)

// ErrEngineCollectionSettledZero reports a due engine renewal whose recurring
// discount reduced the period total to zero: the renewal invoice and next
// period were settled inline without a provider charge.
var ErrEngineCollectionSettledZero = fmt.Errorf("%w: engine subscription renewed at zero total", intents.ErrRebillNotRetryable)

// ErrEngineCollectionDuplicateSibling reports that charging this engine
// subscription was suppressed because the customer already holds another live
// active sibling subscription covering the same product or tier group.
var ErrEngineCollectionDuplicateSibling = fmt.Errorf("%w: %w", ErrEngineCollectionNotDue, intents.ErrDuplicateSiblingActive)

// AdmitDueSubscriptionCollection freezes one due engine obligation. Existing
// accepted work is recovered before a hold can refuse a new admission.
func (s *Collector) AdmitDueSubscriptionCollection(ctx context.Context, subscriptionID uuid.UUID, admittedAt time.Time) (gen.BillingAction, error) {
	in, _, err := s.admitSubscriptionCollection(ctx, subscriptionID, admittedAt, uuid.Nil, "", nil)
	return in, err
}

// AdmitCustomerSubscriptionCollection uses the same locked obligation and
// receipt custody as scheduled collection. A verified customer may bypass only
// retry delay after a released attempt, never unresolved financial ownership.
func (s *Collector) AdmitCustomerSubscriptionCollection(ctx context.Context, subscriptionID, customer uuid.UUID, key string, method *uuid.UUID, principal billingauth.Payer) (gen.BillingAction, bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return gen.BillingAction{}, false, err
	}
	if billingauth.ValidatePayer(&principal) != nil || principal.CredentialClass != billingauth.CredentialClassUserSession || principal.Invoker != "" || principal.MerchantID != mid || principal.SubjectID != customer.String() {
		return gen.BillingAction{}, false, ErrCustomerSessionRequired
	}
	if customer == uuid.Nil || strings.TrimSpace(key) == "" || len(key) > 255 || (method != nil && *method == uuid.Nil) {
		return gen.BillingAction{}, false, errors.New("customer and a 1-255 byte retry key required")
	}
	return s.admitSubscriptionCollection(ctx, subscriptionID, s.now(), customer, payments.CustomerPaymentKey(subscriptions.TypeManualRebill, customer, strings.TrimSpace(key)), method)
}

func (s *Collector) admitSubscriptionCollection(ctx context.Context, subscriptionID uuid.UUID, admittedAt time.Time, customer uuid.UUID, customerKey string, requestedMethod *uuid.UUID) (gen.BillingAction, bool, error) {
	replayed := false
	settledZero := false
	duplicateSibling := false

	var accepted gen.BillingAction
	var admittedProbeToken uint64
	var admittedSkipped []failoverSkippedPSP
	mid, err := merchant.Require(ctx)
	if err != nil {
		return accepted, replayed, err
	}
	if admittedAt.IsZero() {
		return accepted, replayed, errors.New("engine admission time is required")
	}
	admittedAt = admittedAt.UTC().Truncate(time.Microsecond)
	repo := subscriptions.NewSubscriptionRepo(s.deps.db)
	var observed *models.Subscription
	for attempt := range 2 {
		observed, err = repo.GetByID(ctx, subscriptionID)
		if err != nil {
			return accepted, replayed, err
		}
		attemptCtx := ctx
		if pre, perr := subscriptions.PrecomputeRenewalExternalTax(ctx, s.deps.db, observed, admittedAt); perr != nil {
			return accepted, replayed, perr
		} else if pre != nil {
			attemptCtx = tax.WithPrecomputed(ctx, pre)
		}
		replayed = false
		settledZero = false
		duplicateSibling = false
		err = s.deps.db.MerchantTx(attemptCtx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.deps.db.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: observed.CustomerID}); err != nil {
				return err
			}
			sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
			if err != nil {
				return err
			}
			if customer != uuid.Nil {
				if sub.CustomerID != customer {
					return pgx.ErrNoRows
				}
				prior, err := intents.NewStore(d).GetByIdempotencyKey(ctx, customerKey)
				if err == nil {
					if prior.IntentType != subscriptions.TypeSubscriptionCollection {
						return intents.ErrRebillKeyConflict
					}
					p, decodeErr := subscriptions.DecodeSubscriptionCollectionPayload(prior)
					if decodeErr != nil {
						return decodeErr
					}
					if p.Renewal.SubscriptionID != sub.ID || p.Renewal.CustomerID != customer || p.Initiator != charge.InitiatorCustomer || !sameEngineMethodRequest(p.RequestedPaymentMethodID, requestedMethod) {
						return intents.ErrRebillKeyConflict
					}
					accepted, replayed = prior, true
					return nil
				}
				if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			if sub.CustomerID != observed.CustomerID || sub.CollectionPolicy != models.CollectionPolicyEngine || (sub.Rail != models.RailNMI && sub.Rail != models.RailStripe) || sub.RailSubscriptionID != "" {
				return errors.New("subscription is not an engine-owned card obligation")
			}
			current, err := q.GetUnresolvedSubscriptionCollection(ctx, gen.GetUnresolvedSubscriptionCollectionParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID})
			if err == nil {
				currentPayload, decErr := subscriptions.DecodeSubscriptionCollectionPayload(current)
				if decErr != nil {
					return decErr
				}
				res, cerr := intents.ResolveConflict(ctx, q, mid.UUID(), current, intents.ConflictPolicy{
					CustomerInitiated: customer != uuid.Nil,
					SupersedeReason:   "superseded by customer self-service retry",
					InProgressError:   intents.ErrRebillInProgress,
					SkipCheck: func(ctx context.Context) (string, error, error) {
						hasSibling, sibErr := q.HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
							MerchantID:     mid.UUID(),
							CustomerID:     sub.CustomerID,
							SubscriptionID: sub.ID,
						})
						if sibErr != nil {
							return "", nil, sibErr
						}
						if hasSibling {
							return "engine collection skipped: customer already holds another live active sibling subscription", ErrEngineCollectionDuplicateSibling, nil
						}
						return "", nil, nil
					},
					OnReplay: func(_ gen.BillingAction) error {
						if requestedMethod != nil && *requestedMethod != currentPayload.PaymentMethodID {
							return intents.ErrRebillKeyConflict
						}
						return nil
					},
				})
				switch res {
				case intents.ConflictSuperseded:
					// Superseded cleanly; proceed to admit customer retry below.
				case intents.ConflictSkipped:
					duplicateSibling = true
					return nil
				default:
					if cerr != nil {
						return cerr
					}
					accepted, replayed = current, true
					return nil
				}
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			quote, err := s.quoteRenewalTerms(ctx, d, sub, admittedAt, customer)
			if err != nil {
				return err
			}
			terms, attemptNum, failures := quote.terms, quote.attempt, quote.declines
			var invoiceID uuid.UUID
			var invoiceIDPtr *uuid.UUID
			var creditedAmount int64
			if existing, invErr := q.GetRenewalInvoice(ctx, gen.GetRenewalInvoiceParams{
				MerchantID:     mid.UUID(),
				SubscriptionID: sub.ID,
				PeriodStartsAt: terms.PeriodStart.UTC(),
			}); invErr == nil && existing.Status == string(billing.InvoiceOpen) {
				invoiceID = existing.ID
				id := existing.ID
				invoiceIDPtr = &id
				creditedAmount = existing.CreditedAmount
			} else if invErr != nil && !errors.Is(invErr, pgx.ErrNoRows) {
				return invErr
			}
			readOnlySystem := customer == uuid.Nil && (controls.View{DB: d}).Posture(ctx, mid.UUID()).ReadOnly()
			if terms.Amount > creditedAmount && !terms.BuysCredit() {
				hasBalance, berr := customerHasFiatCreditBalance(ctx, d, sub.CustomerID, terms.Currency, admittedAt)
				if berr != nil {
					return berr
				}
				if hasBalance {
					if readOnlySystem {
						avail, aerr := previewFiatCredit(ctx, q, mid.UUID(), sub.CustomerID, terms.Currency, renewalTermsAllocations(terms, creditedAmount), admittedAt)
						if aerr != nil {
							return aerr
						}
						if creditedAmount+avail >= terms.Amount {
							return ErrEngineCollectionNotDue
						}
					} else {
						inv, oerr := invoices.OpenRenewal(ctx, q, mid.UUID(), RenewalInvoiceOf(terms), admittedAt)
						if oerr != nil {
							return oerr
						}
						inv, oerr = q.LockInvoice(ctx, gen.LockInvoiceParams{MerchantID: mid.UUID(), ID: inv.ID})
						if oerr != nil {
							return oerr
						}
						allocs := renewalTermsAllocations(terms, inv.CreditedAmount)
						if len(allocs) > 0 {
							invID := inv.ID
							drawn, derr := drawFiatCredit(ctx, d, admittedAt, sub.CustomerID, inv.Currency, allocs, "renewal", ledger.Coord{
								Operation: ledger.OpInvoice,
								Source:    "renewal_credit",
								SourceID:  fmt.Sprintf("%s:%d", inv.ID, inv.CreditedAmount),
							}, &invID)
							if derr != nil {
								return derr
							}
							if drawn > 0 {
								inv, oerr = q.ApplyCreditBalanceToRenewalInvoice(ctx, gen.ApplyCreditBalanceToRenewalInvoiceParams{
									MerchantID: mid.UUID(),
									ID:         inv.ID,
									Amount:     drawn,
									Now:        admittedAt,
								})
								if oerr != nil {
									return oerr
								}
							}
						}
						invoiceID = inv.ID
						id := inv.ID
						invoiceIDPtr = &id
						creditedAmount = inv.CreditedAmount
					}
				}
			}
			chargeAmount := max(terms.Amount-creditedAmount, 0)
			if chargeAmount == 0 {
				if readOnlySystem {
					return ErrEngineCollectionNotDue
				}
				prevEnd := sub.CurrentPeriodEndsAt.UTC()
				if invoiceID == uuid.Nil {
					invoice, oerr := invoices.OpenRenewal(ctx, q, mid.UUID(), RenewalInvoiceOf(terms), admittedAt)
					if oerr != nil {
						return oerr
					}
					invoiceID = invoice.ID
				}
				lc := subscriptions.NewSubscriptionLifecycleService(d, nil, nil, nil, payments.NewPaymentService(d, s.deps.clock), s.deps.clock)
				lc.SetConfig(s.deps.config)
				if err := lc.RenewMembership(ctx, &subscriptions.RenewMembershipParams{
					Prepared:          &terms,
					PreviousPeriodEnd: &prevEnd,
					Rail:              sub.Rail,
					Amount:            0,
					CreditedAmount:    creditedAmount,
					AmountProvided:    true,
					Currency:          terms.Currency,
				}); err != nil {
					return err
				}
				if err := invoices.RenewalPaid(ctx, d, mid.UUID(), invoiceID, uuid.Nil, nil, "", admittedAt, s.deps.clock, false); err != nil {
					return err
				}
				settledZero = true
				if !terms.PeriodEnd.After(admittedAt) {
					return controls.QueueDue(ctx, q, mid.UUID())
				}
				return nil
			}
			if requestedMethod != nil {
				charged, merr := subscriptions.PaymentMethodOf(ctx, d.Gen(ctx), sub)
				if merr != nil {
					return merr
				}
				if charged == nil || *requestedMethod != *charged {
					return intents.ErrRebillUnsupported
				}
			}
			method, instrument, binding, err := s.engineCollectionMethod(ctx, d, sub)
			if err != nil {
				return err
			}
			targetRail := method.Rail
			var failoverGroupID *uuid.UUID
			admittedProbeToken = 0
			admittedSkipped = nil
			if method.PspID == nil {
				fc := loadPaymentFailoverConfig(ctx, d)
				if fc != nil && fc.Enabled && fc.AllowMIT {
					gid := uuidutil.NewV7()
					failoverGroupID = &gid
					configuration := merchants.Of(s.deps.db)
					var primaryKey string
					if configuration != nil {
						if sc, found, serr := configuration.PSPScopeByID(ctx, mid, instrument.PSPID); serr == nil && found {
							primaryKey = sc.Key
							if sc.Rail != "" {
								targetRail = sc.Rail
							}
						}
					}
					primaryRes, primarySkip := filterHealthyPSPCandidates(ctx, mid.UUID(), []psphealth.Candidate{
						{PSPID: instrument.PSPID, Key: primaryKey, Rail: targetRail},
					}, s.deps.breaker, merchantconfig.BreakerConfigOf(fc), s.deps.pspDisarmed)
					if len(primaryRes.Healthy) == 1 && !primaryRes.AllOpenFailSafe {
						admittedProbeToken = primaryRes.Healthy[0].ProbeToken
					} else {
						// Primary PSP is degraded (circuit-open/disarmed/held): try pre-dispatch skip to an MIT-eligible backup PSP.
						if len(primaryRes.Healthy) == 1 && primaryRes.Healthy[0].ProbeToken != 0 && s.deps.breaker != nil {
							s.deps.breaker.ReleaseProbe(mid.UUID(), primaryRes.Healthy[0].PSPID, primaryRes.Healthy[0].ProbeToken)
						}
						ri := renewalFailoverRoutingInput(ctx, s.deps.prices, terms.PriceID, terms.Currency)
						backups, mitSkipped, berr := resolveMITFailoverCandidates(ctx, d, configuration, s.deps.breaker, s.deps.pspDisarmed, fc, method, instrument.Mandate, charge.AgreementRecurring, ri, map[uuid.UUID]bool{instrument.PSPID: true})
						if berr == nil && len(backups) > 0 {
							for i := 1; i < len(backups); i++ {
								if backups[i].ProbeToken != 0 && s.deps.breaker != nil {
									s.deps.breaker.ReleaseProbe(mid.UUID(), backups[i].PSPID, backups[i].ProbeToken)
								}
							}
							chosenBackup := backups[0]
							nextBinding, bindErr := engineCollectionBinding(ctx, s.custodiansRegistry(), q, configuration, method, chosenBackup.PSPID, s.deps.hyperSwitchDeploymentURL())
							if bindErr == nil {
								primaryPSPID := instrument.PSPID
								targetRail = chosenBackup.Rail
								instrument = payments.FreezeInstrument(method, chosenBackup.PSPID)
								instrument.Mandate = chosenBackup.Mandate
								if chosenBackup.NetworkTransactionID != "" {
									instrument.NetworkTransactionID = chosenBackup.NetworkTransactionID
								}
								binding = nextBinding
								admittedProbeToken = chosenBackup.ProbeToken
								if len(primarySkip) == 0 {
									primarySkip = []failoverSkippedPSP{{Key: primaryKey, PSPID: primaryPSPID.String(), Rail: method.Rail, Reason: string(psphealth.SkipReasonCircuitOpen)}}
								}
								admittedSkipped = append(primarySkip, mitSkipped...)
							} else if chosenBackup.ProbeToken != 0 && s.deps.breaker != nil {
								s.deps.breaker.ReleaseProbe(mid.UUID(), chosenBackup.PSPID, chosenBackup.ProbeToken)
							}
						}
					}
				}
			}
			minor, err := moneyutil.NativeToRailMinorExact(terms.Currency, chargeAmount)
			if err != nil {
				return err
			}
			if customer != uuid.Nil {
				if err := intents.AdmitCustomerRetry(ctx, d, sub, method.ID); err != nil {
					return err
				}
			}
			key := subscriptions.SubscriptionCollectionKey(sub.ID, *sub.CurrentPeriodEndsAt, attemptNum)
			initiator, origin, actor := charge.InitiatorMerchant, intents.OriginSystem, ""
			if customer != uuid.Nil {
				key = customerKey
				initiator = charge.InitiatorCustomer
				origin = intents.OriginUser
				actor = customer.String()
			}
			payload := subscriptions.SubscriptionCollectionPayload{
				InvoiceCaptchaSubjects: intents.InvoiceCaptchaSubjects(ctx), Initiator: initiator, RequestedPaymentMethodID: requestedMethod,
				Attempt: attemptNum, FailureCount: failures, CreditedAmount: creditedAmount, Renewal: terms,
				PreviousPeriodEnd: sub.CurrentPeriodEndsAt.UTC(), AcceptedAt: admittedAt, PaymentMethodID: method.ID,
				Instrument: instrument, CustodianBinding: binding, AmountMinor: minor,
				OrderReference: subscriptions.ObligationOrderReference(sub.ID, sub.CurrentPeriodEndsAt.UTC()), InvoiceID: invoiceID,
			}
			amount := chargeAmount
			accepted, err = intents.NewStore(d).Enqueue(ctx, intents.EnqueueParams{
				MerchantID: mid.UUID(), Provider: targetRail, IntentType: subscriptions.TypeSubscriptionCollection,
				SubscriptionID: &sub.ID, PriceID: &terms.PriceID,
				PaymentMethodID: &method.ID, CustomerID: &sub.CustomerID, InvoiceID: invoiceIDPtr,
				Amount: &amount, Currency: terms.Currency,
				PspID: instrument.PSPID, CustodianID: engineCustodianID(method),
				Payload: payload, IdempotencyKey: key, NextAttemptAt: admittedAt,
				Origin: origin, Actor: actor, OriginReason: "accepted engine renewal", Inline: customer != uuid.Nil,
				FailoverGroupID: failoverGroupID, FailoverHop: 0,
			})
			if err != nil {
				return err
			}
			if accepted.IntentType != subscriptions.TypeSubscriptionCollection {
				return intents.ErrRebillKeyConflict
			}
			return nil
		})
		if errors.Is(err, tax.ErrExternalRecalcNeeded) && attempt == 0 {
			continue
		}
		break
	}
	if err == nil && duplicateSibling {
		return gen.BillingAction{}, false, ErrEngineCollectionDuplicateSibling
	}
	if err == nil && settledZero {
		return accepted, false, ErrEngineCollectionSettledZero
	}
	if err == nil && !replayed && accepted.ID != uuid.Nil {
		rememberActionProbeToken(accepted.ID, admittedProbeToken)
		if len(admittedSkipped) > 0 {
			recordFailoverSkippedEvidence(ctx, s.deps.db, accepted.ID, admittedSkipped)
		}
	}
	return accepted, replayed, err
}

// OpenDueRenewalInvoice opens the renewal invoice of a due subscription whose
// card cannot be charged: its customer pays it once the card is fixed.
func (s *Collector) OpenDueRenewalInvoice(ctx context.Context, subscriptionID uuid.UUID, at time.Time) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	at = at.UTC().Truncate(time.Microsecond)
	repo := subscriptions.NewSubscriptionRepo(s.deps.db)
	for attempt := range 2 {
		observed, err := repo.GetByID(ctx, subscriptionID)
		if err != nil {
			return err
		}
		attemptCtx := ctx
		if pre, perr := subscriptions.PrecomputeRenewalExternalTax(ctx, s.deps.db, observed, at); perr != nil {
			return perr
		} else if pre != nil {
			attemptCtx = tax.WithPrecomputed(ctx, pre)
		}
		err = s.deps.db.MerchantTx(attemptCtx, func(ctx context.Context, tx pgx.Tx) error {
			d := s.deps.db.NewWithPgxTx(tx)
			q := d.Gen(ctx)
			if _, err := q.LockCustomerForSpend(ctx, gen.LockCustomerForSpendParams{MerchantID: mid.UUID(), ID: observed.CustomerID}); err != nil {
				return err
			}
			sub, err := subscriptions.NewSubscriptionRepo(d).GetByIDForUpdate(ctx, subscriptionID)
			if err != nil || !subscriptions.EngineRenewalDue(sub, at) {
				return err
			}
			terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, at)
			if err != nil {
				return err
			}
			if terms, err = subscriptions.SelectEngineRenewalPeriod(terms, sub.Status, at); err != nil {
				return err
			}
			// The card cannot be charged: the customer pays it by its case's end.
			renewal := RenewalInvoiceOf(terms)
			renewal.CollectionMethod = string(billing.CollectSendInvoice)
			_, err = invoices.OpenRenewal(ctx, q, mid.UUID(), renewal, at)
			return err
		})
		if errors.Is(err, tax.ErrExternalRecalcNeeded) && attempt == 0 {
			continue
		}
		return err
	}
	return nil
}

func sameEngineMethodRequest(a, b *uuid.UUID) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func renewalFailoverRoutingInput(ctx context.Context, prices *catalog.PriceService, priceID uuid.UUID, currency string) RoutingInput {
	fallback := RoutingInput{
		Mode:  models.PurchaseSubscription,
		Price: &models.Price{Currency: currency},
	}
	if prices == nil || priceID == uuid.Nil {
		return fallback
	}
	loaded, err := prices.GetWithProductByIDs(ctx, []uuid.UUID{priceID})
	if err != nil {
		return fallback
	}
	price := loaded[priceID]
	if price == nil {
		return fallback
	}
	if price.Currency != currency {
		cp := *price
		cp.Currency = currency
		price = &cp
	}
	return RoutingInput{
		Mode:    models.PurchaseSubscription,
		Price:   price,
		Product: price.Product,
	}
}

// RenewalInvoiceOf is the renewal invoice of terms' period.
func RenewalInvoiceOf(terms subscriptions.RenewalTerms) invoices.Renewal {
	hours := new(int(terms.PeriodEnd.Sub(terms.PeriodStart) / time.Hour))
	if terms.RecurringIntervalMonths != nil {
		hours = nil
	}
	var lines []invoices.RenewalLine
	if len(terms.Items) > 0 {
		lines = make([]invoices.RenewalLine, 0, len(terms.Items))
		for _, item := range terms.Items {
			desc := item.Description
			if desc == "" {
				desc = item.ProductName
			}
			itemID := item.SubscriptionItemID
			lines = append(lines, invoices.RenewalLine{
				SubscriptionItemID:    &itemID,
				PriceID:               item.PriceID,
				ProductID:             item.ProductID,
				Description:           desc,
				Quantity:              subscriptions.CloneQuantity(item.Quantity),
				UnitAmount:            item.UnitAmount,
				Amount:                item.Amount,
				DiscountAmount:        item.DiscountAmount,
				TaxAmount:             item.TaxAmount,
				TaxInclusiveAmount:    item.TaxInclusiveAmount,
				BillingIntervalHours:  hours,
				BillingIntervalMonths: terms.RecurringIntervalMonths,
				AccessDurationHours:   item.AccessDurationHours,
				CreditGrant:           item.CreditGrant,
			})
		}
	}
	return invoices.Renewal{SubscriptionID: terms.SubscriptionID, CustomerID: terms.CustomerID, PriceID: terms.PriceID, ProductID: terms.ProductID,
		Description: terms.ProductName, Quantity: terms.Quantity, Subtotal: terms.GrossAmount(), DiscountAmount: terms.DiscountAmount,
		TaxAmount: terms.TaxAmount, TaxInclusiveAmount: terms.TaxInclusiveAmount, Amount: terms.Amount,
		DiscountID: terms.DiscountID, DiscountCodeID: terms.DiscountCodeID, DiscountSnapshot: terms.DiscountSnapshot,
		TaxProvider: terms.TaxProvider, TaxProviderKey: terms.TaxProviderKey, TaxBehavior: terms.TaxBehavior, TaxValuation: terms.TaxValuation,
		TaxCalculationID: terms.TaxCalculationID, TaxAddress: terms.TaxAddress,
		TaxExempt: terms.TaxExempt, CustomerTaxID: terms.CustomerTaxID, TaxLines: terms.TaxLines,
		Currency:    terms.Currency,
		PeriodStart: terms.PeriodStart, PeriodEnd: terms.PeriodEnd, BillingIntervalHours: hours, BillingIntervalMonths: terms.RecurringIntervalMonths, AccessDurationHours: terms.AccessDurationHours,
		CreditGrant: terms.CreditGrant, Lines: lines}
}

// renewalTermsQuote holds the frozen renewal terms, attempt ordinal, and
// charged declines count for a due engine subscription before credit drawdown
// or payment method selection.
type renewalTermsQuote struct {
	terms    subscriptions.RenewalTerms
	attempt  int
	declines int
}

// quoteRenewalTerms freezes the due period, attempt ordinal, and terms of sub
// under lock without writing anything or requiring a payment method yet so
// prepaid fiat credit coverage can be evaluated before checking the card.
func (s *Collector) quoteRenewalTerms(ctx context.Context, d *db.DB, sub *models.Subscription, admittedAt time.Time, customer uuid.UUID) (renewalTermsQuote, error) {
	var quote renewalTermsQuote
	mid, err := merchant.Require(ctx)
	if err != nil {
		return quote, err
	}
	q := d.Gen(ctx)
	// An unresolved upgrade or mid-cycle item mutation owns the membership:
	// it either replaces/updates it or releases it untouched.
	if _, err := q.GetConflictingInitialEnrollmentOperation(ctx, gen.GetConflictingInitialEnrollmentOperationParams{MerchantID: mid.UUID(), CustomerID: sub.CustomerID, ProductID: sub.ProductID}); err == nil {
		return quote, subscriptions.ErrRenewalHeldByUpgrade
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return quote, err
	}
	if _, err := q.GetUnresolvedSubscriptionInitialMembership(ctx, gen.GetUnresolvedSubscriptionInitialMembershipParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID}); err == nil {
		return quote, subscriptions.ErrRenewalHeldByUpgrade
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return quote, err
	}
	hasSibling, err := q.HasActiveSiblingSubscription(ctx, gen.HasActiveSiblingSubscriptionParams{
		MerchantID:     mid.UUID(),
		CustomerID:     sub.CustomerID,
		SubscriptionID: sub.ID,
	})
	if err != nil {
		return quote, err
	}
	if hasSibling {
		return quote, ErrEngineCollectionDuplicateSibling
	}
	c, hasCase, err := subscriptions.CaseFor(ctx, d, sub)
	if err != nil {
		return quote, err
	}
	if !subscriptions.EngineCollectionDue(sub, c, hasCase, admittedAt, customer != uuid.Nil) {
		return quote, ErrEngineCollectionNotDue
	}
	quote.declines = c.Declines
	attempt := 0
	previous, err := q.GetLatestSubscriptionCollectionForPeriod(ctx, gen.GetLatestSubscriptionCollectionForPeriodParams{MerchantID: mid.UUID(), SubscriptionID: sub.ID, PreviousPeriodEnd: sub.CurrentPeriodEndsAt.UTC()})
	if err == nil {
		if previous.Status == intents.StatusDiscarded && customer == uuid.Nil && intents.Origin(previous.Origin) == intents.OriginSystem && c.NextAttemptAt == nil {
			return quote, ErrEngineCollectionNotDue
		}
		if previous.Status != intents.StatusFailedTerminal && previous.Status != intents.StatusDiscarded && previous.Status != intents.StatusSuperseded {
			return quote, errors.New("previous engine obligation has not been released")
		}
		if err := intents.ValidateSubscriptionCollectionTerminal(previous); err != nil {
			return quote, err
		}
		old, err := subscriptions.DecodeSubscriptionCollectionPayload(previous)
		if err != nil {
			return quote, err
		}
		if old.Attempt >= math.MaxInt32 {
			return quote, errors.New("engine attempt ordinal exceeds ledger integer range")
		}
		attempt = old.Attempt + 1
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return quote, err
	}
	terms, err := subscriptions.PrepareRenewalTerms(ctx, d, sub, admittedAt)
	if err != nil {
		return quote, err
	}
	terms, err = subscriptions.SelectEngineRenewalPeriod(terms, sub.Status, admittedAt)
	if err != nil {
		return quote, err
	}
	quote.terms, quote.attempt = terms, attempt
	return quote, nil
}
