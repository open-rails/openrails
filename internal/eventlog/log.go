// Package eventlog exposes committed merchant facts without managing readers.
package eventlog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/ccoveille/go-safecast/v2"
	"github.com/jackc/pgx/v5"
	shared "github.com/open-rails/helpers/eventlog"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/retention"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// eventRetention keeps committed facts 90 days for readers to catch up; an
// older cursor gets event_cursor_expired.
const eventRetention = retention.EventLog

func invalid(message string) error {
	return apperr.New(http.StatusBadRequest, billing.CodeInvalidCursor, message).WithParam("cursor")
}
func expired() error {
	return apperr.New(http.StatusGone, billing.CodeEventCursorExpired, "event cursor is no longer retained; resynchronize current state").WithParam("cursor")
}

// List uses shared cursor, retention and paging mechanics over the existing
// committed SQL journal. Domain capture/deferred flush remain unchanged. reg
// is the merchant's currency registry, which its events' money is read at.
func List(ctx context.Context, database *db.DB, merchantID billing.MerchantID, reg currency.Registry, query billing.EventListParams, now time.Time) (billing.EventPage, error) {
	if merchantID.IsZero() {
		return billing.EventPage{}, apperr.Invalidf("merchant is required")
	}
	if scoped, ok := merchant.FromContext(ctx); ok && scoped != merchantID {
		return billing.EventPage{}, apperr.Invalidf("event merchant differs from the authorized scope")
	}
	var env billing.MerchantEnvironment
	log := shared.Log{Source: "openrails", Scope: merchantID.String(), Retention: eventRetention, Now: func() time.Time { return now }, NormalizeQuery: normalizeQuery, ReadSnapshot: func(ctx context.Context, fn func(shared.Snapshot) error) error {
		return database.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			row, err := q.GetPlatformMerchant(ctx, merchantID.UUID())
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: %s (%w)", billing.ErrMerchantNotFound, merchantID, billing.ErrNotFound)
			}
			if err != nil {
				return err
			}
			env = billing.MerchantEnvironment(row.Environment)
			return fn(snapshot{q: q, mid: merchantID})
		})
	}}
	p, err := log.ListEvents(ctx, shared.Query{After: query.Cursor, Types: query.Types, Limit: query.Limit})
	if errors.Is(err, shared.ErrInvalidCursor) {
		err = invalid("invalid event cursor")
	}
	if errors.Is(err, shared.ErrExpiredCursor) {
		err = expired()
	}
	if errors.Is(err, shared.ErrInvalidQuery) {
		param := "type"
		if query.Limit < 0 || query.Limit > shared.MaxLimit {
			param = "limit"
		}
		msg := strings.TrimPrefix(err.Error(), shared.ErrInvalidQuery.Error()+": ")
		err = apperr.New(http.StatusBadRequest, billing.CodeInvalidQuery, msg).WithParam(param)
	}
	out := billing.EventPage{Data: []billing.Event{}, NextCursor: p.NextCursor, HasMore: p.HasMore, RetentionSeconds: p.RetentionSeconds}
	if err != nil {
		return out, err
	}
	for _, e := range p.Events {
		data, err := WireData(reg, e.Data)
		if err != nil {
			return billing.EventPage{}, fmt.Errorf("event %s: %w", e.ID, err)
		}
		out.Data = append(out.Data, billing.Event{ID: e.ID, MerchantID: merchantID, Environment: env, Source: e.Source, Type: e.Type, Version: e.Version, OccurredAt: e.OccurredAt, RecordedAt: e.RecordedAt, Subject: billing.EventSubject{Type: e.Subject.Type, ID: e.Subject.ID}, Data: data})
	}
	return out, nil
}

type snapshot struct {
	q   *gen.Queries
	mid billing.MerchantID
}

func (s snapshot) Stream(ctx context.Context, cutoff time.Time) (shared.Stream, error) {
	head, err := s.q.GetEventLogStream(ctx, s.mid.UUID())
	if err != nil {
		return shared.Stream{}, err
	}
	out := shared.Stream{Epoch: head.Epoch.String(), Head: shared.Position{Number: head.Position, ID: head.HeadID}, Floor: shared.Position{Number: head.PrunedThrough, ID: head.PrunedID}}
	floor, err := s.q.GetExpiredEventLogBoundary(ctx, gen.GetExpiredEventLogBoundaryParams{MerchantID: s.mid.UUID(), Cutoff: cutoff})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	if floor.Position > out.Floor.Number {
		out.Floor = shared.Position{Number: floor.Position, ID: floor.ID}
	}
	return out, nil
}
func (s snapshot) Boundary(ctx context.Context, pos int64) (string, error) {
	id, err := s.q.GetEventLogBoundary(ctx, gen.GetEventLogBoundaryParams{MerchantID: s.mid.UUID(), Position: pos})
	if errors.Is(err, pgx.ErrNoRows) {
		err = shared.ErrExpiredCursor
	}
	return id, err
}
func (s snapshot) Events(ctx context.Context, after int64, types []string, limit int) ([]shared.Record, error) {
	rowLimit, err := safecast.Convert[int32](limit)
	if err != nil {
		return nil, err
	}
	var rows []gen.ListEventLogRow
	if len(types) == 0 {
		rows, err = s.q.ListEventLog(ctx, gen.ListEventLogParams{MerchantID: s.mid.UUID(), AfterPosition: after, RowLimit: rowLimit})
	} else {
		var filtered []gen.ListEventLogByTypesRow
		filtered, err = s.q.ListEventLogByTypes(ctx, gen.ListEventLogByTypesParams{MerchantID: s.mid.UUID(), AfterPosition: after, RowLimit: rowLimit, EventTypes: types})
		for _, r := range filtered {
			rows = append(rows, gen.ListEventLogRow(r))
		}
	}
	if err != nil {
		return nil, err
	}
	out := make([]shared.Record, 0, len(rows))
	for _, r := range rows {
		out = append(out, shared.Record{Position: r.Position, Event: shared.Event{ID: r.ID, Source: r.Source, Scope: s.mid.String(), Type: r.EventType, Version: 1, OccurredAt: r.OccurredAt, RecordedAt: r.RecordedAt, Subject: shared.Subject{Type: r.SubjectType, ID: r.SubjectID}, Data: r.Data}})
	}
	return out, nil
}
