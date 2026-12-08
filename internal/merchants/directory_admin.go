package merchants

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/pagination"
)

// The operator's merchant directory. Soft delete is directory state only: the
// merchant leaves the default lists, its credentials resolve nothing and its
// permission group's deletion is pending; every record stays. The gated purge
// is the only path that destroys rows.

// ListDirectory pages the directory, newest first: active merchants unless
// params name statuses, Query matching part of the current name.
func (s *Service) ListDirectory(ctx context.Context, params billing.MerchantListParams) (*billing.ListPage[billing.Merchant], error) {
	limit, err := pagination.Limit(params.PageRequest)
	if err != nil {
		return nil, err
	}
	var status *string
	switch statuses := slices.Compact(slices.Sorted(slices.Values(params.Statuses))); {
	case len(statuses) == 0:
		active := string(billing.MerchantActive)
		status = &active
	case len(statuses) == 1:
		one := string(statuses[0])
		status = &one
	}
	for _, st := range params.Statuses {
		if st != billing.MerchantActive && st != billing.MerchantDeleted {
			return nil, fmt.Errorf("%w: merchant status %q", billing.ErrInvalid, st)
		}
	}
	afterAt, afterID, err := pagination.After(params.Cursor)
	if err != nil {
		return nil, err
	}
	var query *string
	if q := strings.TrimSpace(params.Query); q != "" {
		query = &q
	}
	rows, err := s.database.GenDirectory().ListPlatformMerchants(ctx, gen.ListPlatformMerchantsParams{
		Status: status, Query: query, AfterAt: afterAt, AfterID: afterID, RowLimit: pagination.Fetch(limit),
	})
	if err != nil {
		return nil, err
	}
	cut := pagination.Cut(rows, limit, func(row gen.ListPlatformMerchantsRow) any { return pagination.TimeID{At: row.CreatedAt, ID: row.ID} })
	out := &billing.ListPage[billing.Merchant]{Items: make([]billing.Merchant, 0, len(cut.Items)), HasMore: cut.HasMore, Next: cut.Next}
	for _, row := range cut.Items {
		m := s.directoryMerchant(ctx, row.ID, row.Slug, row.Status, row.Environment, row.PairedMerchantID, row.CustomerAccountMode)
		m.CreatedAt, m.UpdatedAt, m.DeletedAt = row.CreatedAt, row.UpdatedAt, row.DeletedAt
		if err := s.withActivity(ctx, &m); err != nil {
			return nil, err
		}
		out.Items = append(out.Items, m)
	}
	return out, nil
}

// DirectoryEntry is one merchant in any status; billing.ErrMerchantNotFound, which
// is also billing.ErrNotFound, when none.
func (s *Service) DirectoryEntry(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	row, err := s.database.GenDirectory().GetPlatformMerchant(ctx, id.UUID())
	if err != nil {
		return nil, directoryError(id, err)
	}
	m := s.directoryMerchant(ctx, row.ID, row.Slug, row.Status, row.Environment, row.PairedMerchantID, row.CustomerAccountMode)
	m.CreatedAt, m.UpdatedAt, m.DeletedAt = row.CreatedAt, row.UpdatedAt, row.DeletedAt
	if err := s.withActivity(ctx, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// SoftDelete tombstones a merchant; deleting a deleted one changes nothing.
// A group-bound merchant's permission group deletion is then pending
// (CompletePendingGroupDeletions). Once deleted every route refuses it, so its
// customers could neither cancel, pay nor use what they paid for: a merchant
// whose billing still runs (a live or pending subscription, subscription
// access still paid for, an open invoice, an unfinished provider operation) is
// refused with billing.ErrConflict until it is wound down.
func (s *Service) SoftDelete(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	row, err := s.softDeleteIdle(ctx, id)
	if err != nil {
		return nil, err
	}
	s.changed(id)
	if err := s.retired(ctx, id); err != nil {
		return nil, err
	}
	m := s.directoryMerchant(ctx, row.ID, row.Slug, row.Status, row.Environment, row.PairedMerchantID, row.CustomerAccountMode)
	m.CreatedAt, m.UpdatedAt, m.DeletedAt = row.CreatedAt, row.UpdatedAt, row.DeletedAt
	return &m, nil
}

// Restore clears a merchant's tombstone; restoring an active one changes
// nothing. A merchant whose permission group is deleted, or whose rows were
// purged, is billing.ErrConflict, and a name another merchant took meanwhile
// billing.ErrMerchantNameTaken.
func (s *Service) Restore(ctx context.Context, id billing.MerchantID) (*billing.Merchant, error) {
	q := s.database.GenDirectory()
	row, err := q.RestorePlatformMerchant(ctx, id.UUID())
	if errors.Is(err, pgx.ErrNoRows) {
		if exists, xerr := q.MerchantExists(ctx, id.UUID()); xerr != nil {
			return nil, xerr
		} else if exists {
			return nil, fmt.Errorf("%w: a merchant whose permission group is deleted, or whose rows were purged, cannot be restored", billing.ErrConflict)
		}
	}
	if err != nil {
		return nil, directoryError(id, err)
	}
	s.changed(id)
	m := s.directoryMerchant(ctx, row.ID, row.Slug, row.Status, row.Environment, row.PairedMerchantID, row.CustomerAccountMode)
	m.CreatedAt, m.UpdatedAt, m.DeletedAt = row.CreatedAt, row.UpdatedAt, row.DeletedAt
	return &m, nil
}

// directoryMerchant is a directory row with the display name its
// configuration sets.
func (s *Service) directoryMerchant(ctx context.Context, id uuid.UUID, slug, status, environment string, pairedID *uuid.UUID, accountMode string) billing.Merchant {
	env := billing.MerchantEnvironment(environment)
	if env == "" {
		env = billing.MerchantEnvironmentLive
	}
	m := billing.Merchant{
		ID:                  billing.MerchantID(id),
		Slug:                slug,
		Environment:         env,
		PairedMerchantID:    pairedMerchantID(pairedID),
		Status:              billing.MerchantStatus(status),
		CustomerAccountMode: billing.CustomerAccountMode(accountMode),
		RailsArmed:          []billing.Rail{},
	}
	if name := s.DisplayName(ctx, m.ID); name != "" {
		m.DisplayName = &name
	}
	return m
}

// withActivity adds the rails of the merchant's live PSPs and its latest
// payment: merchant-owned rows, one indexed probe each.
func (s *Service) withActivity(ctx context.Context, m *billing.Merchant) error {
	return s.pool.MerchantTx(ctx, m.ID, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		rails, err := q.ListPlatformMerchantRailsArmed(ctx, m.ID.UUID())
		if err != nil {
			return err
		}
		for _, rail := range rails {
			m.RailsArmed = append(m.RailsArmed, billing.Rail(rail))
		}
		last, err := q.GetPlatformMerchantLastPayment(ctx, m.ID.UUID())
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		m.LastPaymentAt = &last
		return nil
	})
}

func directoryError(id billing.MerchantID, err error) error {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("%w: %s (%w)", billing.ErrMerchantNotFound, id, billing.ErrNotFound)
	case errors.As(err, &pg) && pg.Code == "23505":
		return fmt.Errorf("%w: %w", billing.ErrMerchantNameTaken, err)
	}
	return err
}

// softDeleteIdle tombstones id in one transaction with the check that its
// billing no longer runs, under the merchant's row lock: a subscription, an
// invoice, checkout or operation created meanwhile waits for it. A row reopened by an
// update (a resumed subscription) takes no such lock; its route refuses a
// deleted merchant.
func (s *Service) softDeleteIdle(ctx context.Context, id billing.MerchantID) (gen.SoftDeletePlatformMerchantRow, error) {
	var row gen.SoftDeletePlatformMerchantRow
	err := s.database.MerchantTx(merchant.WithID(ctx, id), func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		state, err := q.LockMerchantDeletionState(ctx, id.UUID())
		if err != nil {
			return directoryError(id, err)
		}
		if state.Live {
			live, err := q.MerchantLiveBilling(ctx, gen.MerchantLiveBillingParams{MerchantID: id.UUID(), Now: s.now()})
			if err != nil {
				return err
			}
			var running []string
			for name, on := range map[string]bool{"live subscriptions": live.Subscriptions, "paid access still running": live.PaidAccess,
				"open invoices": live.Invoices, "open checkouts": live.Checkouts, "unfinished provider operations": live.Operations} {
				if on {
					running = append(running, name)
				}
			}
			if len(running) > 0 {
				slices.Sort(running)
				return fmt.Errorf("%w: merchant %s still bills or serves its customers (%s): cancel, settle or let them run out first; to stop its automated charges now, set its writes to limited, which leaves its customers able to cancel", billing.ErrConflict, id, strings.Join(running, ", "))
			}
		}
		row, err = q.SoftDeletePlatformMerchant(ctx, id.UUID())
		if err != nil {
			return directoryError(id, err)
		}
		return nil
	})
	return row, err
}
