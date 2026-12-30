package server

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/server/internal/heldmail"
)

// HeldMail is one customer email currently held in the server's direct-email
// outbox while its merchant is read-only.
type HeldMail struct {
	ID         string              `json:"id"`
	MessageID  string              `json:"message_id,omitempty"`
	CustomerID *billing.CustomerID `json:"customer_id"`
	Channel    string              `json:"channel"`
	Category   string              `json:"category"`
	Address    string              `json:"address,omitempty"`
	Title      string              `json:"title,omitempty"`
	Locale     string              `json:"locale,omitempty"`
	CreatedAt  time.Time           `json:"created_at"`
}

// HeldMailSummary reports how many customer emails are currently held for a
// merchant and their oldest and newest creation timestamps.
type HeldMailSummary struct {
	Count    int64      `json:"count"`
	OldestAt *time.Time `json:"oldest_at"`
	NewestAt *time.Time `json:"newest_at"`
}

// HeldMailListParams filters a merchant's held customer mail page.
type HeldMailListParams struct {
	CustomerID billing.CustomerID `json:"customer_id,omitempty"`
	Category   string             `json:"category,omitempty"`
	Since      time.Time          `json:"since,omitempty"`
	Before     time.Time          `json:"before,omitempty"`
	Limit      int                `json:"limit,omitempty"`
	Cursor     string             `json:"cursor,omitempty"`
}

// HeldMailPage is one newest-first cursor-paginated page of held customer mail.
type HeldMailPage struct {
	Items      []HeldMail `json:"items"`
	NextCursor string     `json:"next_cursor"`
	HasMore    bool       `json:"has_more"`
}

// ReleaseHeldMailParams selects held customer emails to release for delivery
// and records who authorized the release and why. IDs and All are mutually
// exclusive; filter fields require All. When Limit is positive with All,
// matching held emails are released oldest first.
type ReleaseHeldMailParams struct {
	IDs        []string           `json:"ids,omitempty"`
	All        bool               `json:"all,omitempty"`
	CustomerID billing.CustomerID `json:"customer_id,omitempty"`
	Category   string             `json:"category,omitempty"`
	Since      time.Time          `json:"since,omitempty"`
	Before     time.Time          `json:"before,omitempty"`
	Limit      int                `json:"limit,omitempty"`
	By         string             `json:"by"`
	Reason     string             `json:"reason"`
}

// DiscardHeldMailParams selects held customer emails to permanently discard
// and records who authorized the discard and why. IDs and All are mutually
// exclusive; filter fields require All. Only rows in status='held' are
// discarded; when Limit is positive with All, matching held emails are
// discarded oldest first.
type DiscardHeldMailParams struct {
	IDs        []string           `json:"ids,omitempty"`
	All        bool               `json:"all,omitempty"`
	CustomerID billing.CustomerID `json:"customer_id,omitempty"`
	Category   string             `json:"category,omitempty"`
	Since      time.Time          `json:"since,omitempty"`
	Before     time.Time          `json:"before,omitempty"`
	Limit      int                `json:"limit,omitempty"`
	By         string             `json:"by"`
	Reason     string             `json:"reason"`
}

// HeldMailReleaseResult reports how many held customer emails were released.
type HeldMailReleaseResult struct {
	Released int64 `json:"released"`
}

// HeldMailDiscardResult reports how many held customer emails were discarded.
type HeldMailDiscardResult struct {
	Discarded int64 `json:"discarded"`
}

func (s *Server) heldMailService() (*heldmail.Service, error) {
	if s == nil || s.graph == nil || s.graph.Runtime == nil {
		return nil, fmt.Errorf("%w: server runtime is unavailable", billing.ErrInvalid)
	}
	var now func() time.Time
	if s.graph.Runtime.Clock != nil {
		now = s.graph.Runtime.Clock.Now
	}
	return heldmail.New(heldmail.Config{
		DB:       s.graph.Runtime.DB,
		Pool:     s.directEmailPool,
		ReadPool: s.directEmailReadPool,
		Outbox:   s.directEmailOutbox,
		Schema:   directEmailSchema(&s.cfg.Engine),
		Now:      now,
		Logger:   s.log,
	})
}

func (s *Server) heldMailCount(ctx context.Context, mid billing.MerchantID) (int64, error) {
	svc, err := s.heldMailService()
	if err != nil {
		return 0, err
	}
	return svc.Count(ctx, mid)
}

// GetHeldMailSummary returns how many customer emails are currently held for
// merchant along with the oldest and newest held timestamps. Allowed under any
// write posture; returns zero when the direct-email outbox does not exist yet.
func (s *Server) GetHeldMailSummary(ctx context.Context, merchant billing.MerchantID) (*HeldMailSummary, error) {
	svc, err := s.heldMailService()
	if err != nil {
		return nil, err
	}
	sum, err := svc.Summary(ctx, merchant)
	if err != nil {
		return nil, err
	}
	return &HeldMailSummary{
		Count:    sum.Count,
		OldestAt: sum.OldestAt,
		NewestAt: sum.NewestAt,
	}, nil
}

// ListHeldMail pages a merchant's held customer emails, newest first. Allowed
// under any write posture; returns an empty page when the outbox does not exist.
func (s *Server) ListHeldMail(ctx context.Context, merchant billing.MerchantID, params HeldMailListParams) (*HeldMailPage, error) {
	svc, err := s.heldMailService()
	if err != nil {
		return nil, err
	}
	page, err := svc.List(ctx, merchant, heldmail.ListParams{
		CustomerID: params.CustomerID,
		Category:   params.Category,
		Since:      params.Since,
		Before:     params.Before,
		Limit:      params.Limit,
		Cursor:     params.Cursor,
	})
	if err != nil {
		return nil, err
	}
	items := make([]HeldMail, len(page.Items))
	for i, it := range page.Items {
		items[i] = HeldMail{
			ID:         it.ID,
			MessageID:  it.MessageID,
			CustomerID: it.CustomerID,
			Channel:    it.Channel,
			Category:   it.Category,
			Address:    it.Address,
			Title:      it.Title,
			Locale:     it.Locale,
			CreatedAt:  it.CreatedAt,
		}
	}
	return &HeldMailPage{
		Items:      items,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	}, nil
}

// ReleaseHeldMail queues held customer emails for delivery and records the
// operator's identity and reason in the merchant's history. Refused with
// billing.ErrConflict while the merchant's effective posture is read-only.
func (s *Server) ReleaseHeldMail(ctx context.Context, merchant billing.MerchantID, params ReleaseHeldMailParams) (*HeldMailReleaseResult, error) {
	svc, err := s.heldMailService()
	if err != nil {
		return nil, err
	}
	n, err := svc.Release(ctx, merchant, heldmail.MutationParams{
		IDs:        params.IDs,
		All:        params.All,
		CustomerID: params.CustomerID,
		Category:   params.Category,
		Since:      params.Since,
		Before:     params.Before,
		Limit:      params.Limit,
		By:         params.By,
		Reason:     params.Reason,
	})
	if err != nil {
		return nil, err
	}
	return &HeldMailReleaseResult{Released: n}, nil
}

// DiscardHeldMail permanently discards held customer emails under any write
// posture and records the operator's identity and reason on each outbox row
// and in the merchant's history.
func (s *Server) DiscardHeldMail(ctx context.Context, merchant billing.MerchantID, params DiscardHeldMailParams) (*HeldMailDiscardResult, error) {
	svc, err := s.heldMailService()
	if err != nil {
		return nil, err
	}
	n, err := svc.Discard(ctx, merchant, heldmail.MutationParams{
		IDs:        params.IDs,
		All:        params.All,
		CustomerID: params.CustomerID,
		Category:   params.Category,
		Since:      params.Since,
		Before:     params.Before,
		Limit:      params.Limit,
		By:         params.By,
		Reason:     params.Reason,
	})
	if err != nil {
		return nil, err
	}
	return &HeldMailDiscardResult{Discarded: n}, nil
}
