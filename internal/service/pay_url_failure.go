package service

import (
	"context"
	"strings"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/iputil"
	"github.com/open-rails/openrails/internal/signals"
)

// portalFailureRateLimitPerMinute caps browser-side portal failure telemetry
// reports per (merchant, client_ip) so a broken client loop never floods
// signals or logs. Requests past the cap succeed silently with 204.
const portalFailureRateLimitPerMinute = 30

// ReportPayURLFailure records that the customer's page could not frame their
// invoice's pay URL as a structured portal.client_failure signal.
func (s *Service) ReportPayURLFailure(ctx context.Context, actor InvoiceActor, id billing.InvoiceID) error {
	invoice, err := s.GetInvoice(ctx, actor, id)
	if err != nil {
		return err
	}
	payableID := invoice.ID.String()
	return s.recordPortalFailure(ctx, actor.ClientIP, billing.ReportPortalFailureParams{
		PayableID: &payableID,
		Surface:   billing.PortalFailureSurfaceEmbedded,
		Driver:    billing.PortalFailureDriverIframe,
		Reason:    billing.PortalFailureIframeLoadTimeout,
	})
}

// ReportCheckoutPayURLFailure records a frame failure for the caller's checkout
// as a structured portal.client_failure signal.
func (s *Service) ReportCheckoutPayURLFailure(ctx context.Context, actor InvoiceActor, id billing.CheckoutSessionID) error {
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.rt.Checkouts.Get(ctx, id, actor.Customer.UUID()); err != nil {
		return err
	}
	payableID := id.String()
	return s.recordPortalFailure(ctx, actor.ClientIP, billing.ReportPortalFailureParams{
		PayableID: &payableID,
		Surface:   billing.PortalFailureSurfaceEmbedded,
		Driver:    billing.PortalFailureDriverIframe,
		Reason:    billing.PortalFailureIframeLoadTimeout,
	})
}

// ReportPortalFailure validates and records one structured client-side payment
// portal failure into the merchant's portal.client_failure signal counter.
func (s *Service) ReportPortalFailure(ctx context.Context, clientIP string, p billing.ReportPortalFailureParams) error {
	if !p.Surface.Valid() {
		return apperr.Invalidf("unknown portal failure surface").WithParam("surface")
	}
	if !p.Driver.Valid() {
		return apperr.Invalidf("unknown portal failure driver").WithParam("driver")
	}
	if !p.Reason.Valid() {
		return apperr.Invalidf("unknown portal failure reason").WithParam("reason")
	}
	if p.PayableID != nil && *p.PayableID != "" {
		raw := *p.PayableID
		if _, err := billing.ParseCheckoutSessionID(raw); err != nil {
			if _, ierr := billing.ParseInvoiceID(raw); ierr != nil {
				return apperr.Invalidf("payable_id must be a checkout session or invoice id").WithParam("payable_id")
			}
		}
	}
	return s.recordPortalFailure(ctx, clientIP, p)
}

func (s *Service) recordPortalFailure(ctx context.Context, clientIP string, p billing.ReportPortalFailureParams) error {
	rt, err := s.runtime()
	if err != nil {
		return err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	if rt.AbuseState != nil {
		ip := iputil.Subscriber(strings.TrimSpace(clientIP))
		subjectIP := rt.AbuseState.HashAddress(ctx, ip)
		if count, _ := rt.AbuseState.Count(ctx, "portal-failure:"+mid.String()+":"+subjectIP, 1, time.Minute); count > portalFailureRateLimitPerMinute {
			return nil
		}
	}
	subject := string(p.Surface) + ":" + string(p.Driver) + ":" + string(p.Reason)
	if rt.Signals != nil {
		rt.Signals.Count(ctx, signals.SignalPortalClientFailure, subject, 1)
	}
	attrs := []any{
		"merchant_id", mid.String(),
		"surface", string(p.Surface),
		"driver", string(p.Driver),
		"reason", string(p.Reason),
	}
	if p.PayableID != nil && *p.PayableID != "" {
		attrs = append(attrs, "payable_id", *p.PayableID)
	}
	if p.PSPID != nil && !p.PSPID.IsZero() {
		attrs = append(attrs, "psp_id", p.PSPID.String())
	}
	if s.Log != nil {
		s.Log.WarnContext(ctx, "portal failure reported", attrs...)
	}
	return nil
}
