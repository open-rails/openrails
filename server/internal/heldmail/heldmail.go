// Package heldmail inspects, releases, and discards customer emails held in
// User Intelligence's direct-email outbox while a merchant is read-only.
package heldmail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/user-intelligence/outbox"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
)

const (
	maxByBytes       = 256
	maxReasonBytes   = 1024
	maxCategoryBytes = 128
	maxListLimit     = 100
	maxDiscardNote   = 1024
)

// Config wires a held-mail Service shared by the server and operator CLI.
type Config struct {
	DB       *db.DB
	Pool     *pgxpool.Pool
	ReadPool *pgxpool.Pool
	Outbox   *outbox.Outbox
	Schema   string
	Now      func() time.Time
	Logger   *slog.Logger
}

// Service operates on a deployment's held direct-email queue in <schema>.outbox.
type Service struct {
	db       *db.DB
	pool     *pgxpool.Pool
	readPool *pgxpool.Pool
	outbox   *outbox.Outbox
	schema   string
	now      func() time.Time
	log      *slog.Logger
}

// Item is one held customer email awaiting operator release or discard.
type Item struct {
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

// Summary reports the size and age span of a merchant's held customer mail.
type Summary struct {
	Count    int64      `json:"count"`
	OldestAt *time.Time `json:"oldest_at"`
	NewestAt *time.Time `json:"newest_at"`
}

// ListParams filters a merchant's held customer mail page.
type ListParams struct {
	CustomerID billing.CustomerID
	Category   string
	Since      time.Time
	Before     time.Time
	Limit      int
	Cursor     string
}

// Page is one newest-first page of held customer emails.
type Page struct {
	Items      []Item `json:"items"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

// MutationParams selects held customer emails to release or discard and records
// who acted and why.
type MutationParams struct {
	IDs        []string
	All        bool
	CustomerID billing.CustomerID
	Category   string
	Since      time.Time
	Before     time.Time
	Limit      int
	By         string
	Reason     string
}

// New constructs a held-mail Service. When Outbox is nil and a PostgreSQL pool
// is available, it builds a non-sending outbox handle for list, release, and
// discard queries.
func New(cfg Config) (*Service, error) {
	schema := strings.TrimSpace(cfg.Schema)
	if schema == "" {
		return nil, fmt.Errorf("%w: messages schema is required", billing.ErrInvalid)
	}
	pool := cfg.Pool
	if pool == nil && cfg.DB != nil {
		pool = cfg.DB.Pool()
	}
	readPool := cfg.ReadPool
	if readPool == nil {
		if cfg.DB != nil && cfg.DB.ReadPool() != nil && cfg.Pool == nil {
			readPool = cfg.DB.ReadPool()
		} else {
			readPool = pool
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	logger := logx.New(cfg.Logger)
	ob := cfg.Outbox
	if ob == nil && pool != nil {
		var err error
		ob, err = outbox.New(outbox.Config{
			Pool:     pool,
			ReadPool: readPool,
			Schema:   schema,
			Logger:   logger,
			Now:      now,
		})
		if err != nil {
			return nil, fmt.Errorf("heldmail: init outbox: %w", err)
		}
	}
	return &Service{
		db:       cfg.DB,
		pool:     pool,
		readPool: readPool,
		outbox:   ob,
		schema:   schema,
		now:      now,
		log:      logger,
	}, nil
}

// Count returns the number of held emails for merchantID without re-reading
// merchant controls; returns 0 cleanly when the outbox table does not exist.
func (s *Service) Count(ctx context.Context, merchantID billing.MerchantID) (int64, error) {
	if s == nil || s.readPool == nil || merchantID.IsZero() {
		return 0, nil
	}
	exists, err := s.outboxExists(ctx, s.readPool)
	if err != nil || !exists {
		return 0, err
	}
	tbl := pgx.Identifier{s.schema, "outbox"}.Sanitize()
	var count int64
	if err := s.readPool.QueryRow(ctx, `SELECT count(*) FROM `+tbl+` WHERE scope = $1 AND status = 'held'`, merchantID.String()).Scan(&count); err != nil {
		return 0, fmt.Errorf("heldmail: count: %w", err)
	}
	return count, nil
}

// Summary validates the merchant and returns the held count and oldest/newest
// timestamps. Allowed under any write posture.
func (s *Service) Summary(ctx context.Context, merchantID billing.MerchantID) (Summary, error) {
	if _, err := s.loadControls(ctx, merchantID); err != nil {
		return Summary{}, err
	}
	if s.readPool == nil {
		return Summary{}, nil
	}
	exists, err := s.outboxExists(ctx, s.readPool)
	if err != nil || !exists {
		return Summary{}, err
	}
	tbl := pgx.Identifier{s.schema, "outbox"}.Sanitize()
	var out Summary
	if err := s.readPool.QueryRow(ctx, `SELECT count(*), min(created_at), max(created_at) FROM `+tbl+` WHERE scope = $1 AND status = 'held'`, merchantID.String()).
		Scan(&out.Count, &out.OldestAt, &out.NewestAt); err != nil {
		return Summary{}, fmt.Errorf("heldmail: summary: %w", err)
	}
	if out.OldestAt != nil {
		t := out.OldestAt.UTC()
		out.OldestAt = &t
	}
	if out.NewestAt != nil {
		t := out.NewestAt.UTC()
		out.NewestAt = &t
	}
	return out, nil
}

// List validates the merchant and returns one newest-first page of held
// customer mail. Allowed under any write posture.
func (s *Service) List(ctx context.Context, merchantID billing.MerchantID, params ListParams) (Page, error) {
	empty := Page{Items: []Item{}}
	if _, err := s.loadControls(ctx, merchantID); err != nil {
		return empty, err
	}
	opts, err := validateListParams(params)
	if err != nil {
		return empty, err
	}
	if s.readPool == nil || s.outbox == nil {
		return empty, nil
	}
	exists, err := s.outboxExists(ctx, s.readPool)
	if err != nil || !exists {
		return empty, err
	}
	scoped, err := s.outbox.ForScope(merchantID.String())
	if err != nil {
		return empty, mapOutboxErr(err)
	}
	p, err := scoped.ListDeliveries(ctx, opts)
	if err != nil {
		return empty, mapOutboxErr(err)
	}
	items := make([]Item, 0, len(p.Items))
	for _, rec := range p.Items {
		items = append(items, recordToItem(rec))
	}
	return Page{
		Items:      items,
		NextCursor: p.NextCursor,
		HasMore:    p.HasMore,
	}, nil
}

// Release transitions matching held customer emails to queued for delivery.
// Refused with billing.ErrConflict while the merchant's effective posture is
// read-only (writes == readonly, book disarmed, or replicas disagree).
func (s *Service) Release(ctx context.Context, merchantID billing.MerchantID, params MutationParams) (int64, error) {
	ctrl, err := s.loadControls(ctx, merchantID)
	if err != nil {
		return 0, err
	}
	req, err := validateMutationParams(params)
	if err != nil {
		return 0, err
	}
	if posture := ctrl.Posture(); posture.ReadOnly() {
		return 0, fmt.Errorf("%w: %s", billing.ErrConflict, posture.Reason)
	}
	if s.pool == nil || s.outbox == nil {
		return 0, nil
	}
	exists, err := s.outboxExists(ctx, s.pool)
	if err != nil || !exists {
		return 0, err
	}
	var affected int64
	if len(req.ids) > 0 {
		affected, err = s.outbox.Release(ctx, merchantID.String(), req.ids)
	} else {
		affected, err = s.outbox.ReleaseAll(ctx, merchantID.String(), outbox.ReleaseFilter{
			Category: req.category,
			UserID:   req.userID,
			Since:    req.since,
			Before:   req.before,
			Limit:    req.limit,
		})
	}
	if err != nil {
		return 0, mapOutboxErr(err)
	}
	if affected > 0 {
		if err := s.recordAudit(ctx, merchantID, billing.LogActionUpdate, "release", affected, req); err != nil {
			return affected, err
		}
	}
	return affected, nil
}

// Discard transitions matching held customer emails to discarded under any
// write posture, recording who discarded them and why on each outbox row and in
// merchant_config_changes. Only rows in status='held' are affected (queued rows
// are never touched), and Limit discards oldest first.
func (s *Service) Discard(ctx context.Context, merchantID billing.MerchantID, params MutationParams) (int64, error) {
	if _, err := s.loadControls(ctx, merchantID); err != nil {
		return 0, err
	}
	req, err := validateMutationParams(params)
	if err != nil {
		return 0, err
	}
	if s.pool == nil {
		return 0, nil
	}
	exists, err := s.outboxExists(ctx, s.pool)
	if err != nil || !exists {
		return 0, err
	}
	note := FormatDiscardNote(req.by, req.reason)
	now := s.now().UTC().Truncate(time.Microsecond)
	tbl := pgx.Identifier{s.schema, "outbox"}.Sanitize()
	query, args := buildDiscardQuery(tbl, note, now, merchantID.String(), req)
	tag, err := s.pool.Exec(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("heldmail: discard deliveries: %w", err)
	}
	affected := tag.RowsAffected()
	if affected > 0 {
		if err := s.recordAudit(ctx, merchantID, billing.LogActionDelete, "discard", affected, req); err != nil {
			return affected, err
		}
	}
	return affected, nil
}

func buildDiscardQuery(tbl, note string, now time.Time, scope string, req normalizedMutation) (string, []any) {
	if len(req.ids) > 0 {
		query := fmt.Sprintf(`UPDATE %s SET status = 'discarded', due_at = NULL, error = $1, updated_at = $2
WHERE scope = $3 AND id = ANY($4::uuid[]) AND status = 'held'`, tbl)
		return query, []any{note, now, scope, req.ids}
	}
	args := []any{note, now, scope}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	where := `scope = $3 AND status = 'held'`
	if req.userID != "" {
		where += ` AND user_id = ` + arg(req.userID)
	}
	if req.category != "" {
		where += ` AND category = ` + arg(req.category)
	}
	if !req.since.IsZero() {
		where += ` AND created_at >= ` + arg(req.since)
	}
	if !req.before.IsZero() {
		where += ` AND created_at < ` + arg(req.before)
	}
	limitClause := ""
	if req.limit > 0 {
		limitClause = "\n\tLIMIT " + arg(req.limit)
	}
	query := fmt.Sprintf(`UPDATE %s SET status = 'discarded', due_at = NULL, error = $1, updated_at = $2
WHERE (scope, id) IN (
	SELECT scope, id FROM %s
	WHERE %s
	ORDER BY created_at ASC, id ASC%s
	FOR UPDATE SKIP LOCKED
)`, tbl, tbl, where, limitClause)
	return query, args
}

func (s *Service) loadControls(ctx context.Context, merchantID billing.MerchantID) (controls.Controls, error) {
	if merchantID.IsZero() {
		return controls.Controls{}, fmt.Errorf("%w: merchant is required", billing.ErrInvalid)
	}
	if s == nil || s.db == nil {
		return controls.Controls{}, errors.New("heldmail: database is unavailable")
	}
	mctx := merchant.WithID(ctx, merchantID)
	ctrl, err := controls.Load(mctx, s.db.Gen(mctx), merchantID.UUID())
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return controls.Controls{}, fmt.Errorf("%w: %s", billing.ErrMerchantNotFound, merchantID)
		}
		return controls.Controls{}, err
	}
	return ctrl, nil
}

func (s *Service) outboxExists(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var exists bool
	table := pgx.Identifier{s.schema, "outbox"}.Sanitize()
	if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		return false, fmt.Errorf("heldmail: check outbox table: %w", err)
	}
	return exists, nil
}

func (s *Service) recordAudit(ctx context.Context, merchantID billing.MerchantID, action billing.LogAction, op string, count int64, req normalizedMutation) error {
	scopeKind := "all"
	if len(req.ids) > 0 {
		scopeKind = "ids"
	}
	fields := map[string]history.FieldChange{
		"operation": afterField(op),
		"count":     afterField(count),
		"scope":     afterField(scopeKind),
	}
	if len(req.ids) > 0 {
		fields["ids"] = afterField(req.ids)
	} else {
		if !req.customerID.IsZero() {
			fields["customer_id"] = afterField(req.customerID.String())
		}
		if req.category != "" {
			fields["category"] = afterField(req.category)
		}
		if !req.since.IsZero() {
			fields["since"] = afterField(req.since.UTC().Format(time.RFC3339))
		}
		if !req.before.IsZero() {
			fields["before"] = afterField(req.before.UTC().Format(time.RFC3339))
		}
		if req.limit > 0 {
			fields["limit"] = afterField(req.limit)
		}
	}
	provenance := history.ProvenanceAt(ctx, s.now().UTC())
	provenance.Actor = history.Staff(req.by)
	provenance.Source = normalizeAuditSource(provenance.Source)
	provenance.Reason = req.reason
	mctx := merchant.WithID(ctx, merchantID)
	if err := s.db.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return history.Record(ctx, s.db.NewWithPgxTx(tx).Gen(ctx), merchantID.UUID(), provenance, history.Entry{
			ObjectType: billing.LogObjectHeldMail,
			ObjectID:   merchantID.String(),
			Action:     action,
			Changes:    history.Fields{Version: history.Version, Fields: fields},
		})
	}); err != nil {
		return fmt.Errorf("heldmail: record %s audit: %w", op, err)
	}
	s.log.InfoContext(ctx, "held mail "+op,
		"merchant_id", merchantID.String(),
		"operation", op,
		"count", count,
		"scope", scopeKind,
		"by", req.by,
		"reason", req.reason,
	)
	return nil
}

type normalizedMutation struct {
	ids        []string
	all        bool
	customerID billing.CustomerID
	userID     string
	category   string
	since      time.Time
	before     time.Time
	limit      int
	by         string
	reason     string
}

func validateListParams(params ListParams) (outbox.ListDeliveriesOptions, error) {
	cat := strings.TrimSpace(params.Category)
	if cat != "" && (len(cat) > maxCategoryBytes || strings.ContainsRune(cat, 0) || !utf8.ValidString(cat)) {
		return outbox.ListDeliveriesOptions{}, fmt.Errorf("%w: invalid category", billing.ErrInvalid)
	}
	var since, before time.Time
	if !params.Since.IsZero() {
		since = params.Since.UTC()
	}
	if !params.Before.IsZero() {
		before = params.Before.UTC()
	}
	if !since.IsZero() && !before.IsZero() && !since.Before(before) {
		return outbox.ListDeliveriesOptions{}, fmt.Errorf("%w: since must precede before", billing.ErrInvalid)
	}
	if params.Limit < 0 || params.Limit > maxListLimit {
		return outbox.ListDeliveriesOptions{}, fmt.Errorf("%w: limit must be 0-%d", billing.ErrInvalid, maxListLimit)
	}
	userID := ""
	if !params.CustomerID.IsZero() {
		userID = params.CustomerID.String()
	}
	return outbox.ListDeliveriesOptions{
		Status:   outbox.StatusHeld,
		UserID:   userID,
		Category: cat,
		Since:    since,
		Before:   before,
		Limit:    params.Limit,
		Cursor:   strings.TrimSpace(params.Cursor),
	}, nil
}

func validateMutationParams(params MutationParams) (normalizedMutation, error) {
	by := strings.TrimSpace(params.By)
	if by == "" || len(by) > maxByBytes || strings.ContainsRune(by, 0) || !utf8.ValidString(by) {
		return normalizedMutation{}, fmt.Errorf("%w: by is required (1-%d valid UTF-8 bytes)", billing.ErrInvalid, maxByBytes)
	}
	reason := strings.TrimSpace(params.Reason)
	if reason == "" || len(reason) > maxReasonBytes || strings.ContainsRune(reason, 0) || !utf8.ValidString(reason) {
		return normalizedMutation{}, fmt.Errorf("%w: reason is required (1-%d valid UTF-8 bytes)", billing.ErrInvalid, maxReasonBytes)
	}
	hasIDs := len(params.IDs) > 0
	if hasIDs && params.All {
		return normalizedMutation{}, fmt.Errorf("%w: ids and all are mutually exclusive", billing.ErrInvalid)
	}
	if !hasIDs && !params.All {
		return normalizedMutation{}, fmt.Errorf("%w: set ids or all", billing.ErrInvalid)
	}
	cat := strings.TrimSpace(params.Category)
	hasFilters := !params.CustomerID.IsZero() || cat != "" || !params.Since.IsZero() || !params.Before.IsZero() || params.Limit != 0
	if !params.All && hasFilters {
		return normalizedMutation{}, fmt.Errorf("%w: customer, category, since, before, and limit require all", billing.ErrInvalid)
	}
	out := normalizedMutation{
		all:    params.All,
		by:     by,
		reason: reason,
	}
	if hasIDs {
		if len(params.IDs) > outbox.MaxOperatorBatchSize {
			return normalizedMutation{}, fmt.Errorf("%w: at most %d ids are allowed", billing.ErrInvalid, outbox.MaxOperatorBatchSize)
		}
		seen := make(map[string]struct{}, len(params.IDs))
		ids := make([]string, 0, len(params.IDs))
		for _, raw := range params.IDs {
			trimmed := strings.TrimSpace(raw)
			parsed, err := uuid.Parse(trimmed)
			if err != nil {
				return normalizedMutation{}, fmt.Errorf("%w: invalid delivery id %q", billing.ErrInvalid, raw)
			}
			canon := parsed.String()
			if _, dup := seen[canon]; dup {
				continue
			}
			seen[canon] = struct{}{}
			ids = append(ids, canon)
		}
		if len(ids) == 0 {
			return normalizedMutation{}, fmt.Errorf("%w: ids must be non-empty", billing.ErrInvalid)
		}
		out.ids = ids
		return out, nil
	}
	if cat != "" && (len(cat) > maxCategoryBytes || strings.ContainsRune(cat, 0) || !utf8.ValidString(cat)) {
		return normalizedMutation{}, fmt.Errorf("%w: invalid category", billing.ErrInvalid)
	}
	if !params.CustomerID.IsZero() {
		out.customerID = params.CustomerID
		out.userID = params.CustomerID.String()
	}
	out.category = cat
	if !params.Since.IsZero() {
		out.since = params.Since.UTC()
	}
	if !params.Before.IsZero() {
		out.before = params.Before.UTC()
	}
	if !out.since.IsZero() && !out.before.IsZero() && !out.since.Before(out.before) {
		return normalizedMutation{}, fmt.Errorf("%w: since must precede before", billing.ErrInvalid)
	}
	if params.Limit < 0 {
		return normalizedMutation{}, fmt.Errorf("%w: limit must be >= 0", billing.ErrInvalid)
	}
	out.limit = params.Limit
	return out, nil
}

// FormatDiscardNote formats the operator attribution stored in outbox.error,
// truncated on a UTF-8 boundary to at most 1024 bytes.
func FormatDiscardNote(by, reason string) string {
	return truncateUTF8("discarded by "+strings.TrimSpace(by)+": "+strings.TrimSpace(reason), maxDiscardNote)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func recordToItem(rec outbox.Record) Item {
	var cust *billing.CustomerID
	if rec.UserID != "" {
		if id, err := billing.ParseCustomerID(rec.UserID); err == nil && !id.IsZero() {
			cust = &id
		}
	}
	return Item{
		ID:         rec.ID,
		MessageID:  rec.MessageID,
		CustomerID: cust,
		Channel:    rec.Channel,
		Category:   rec.Category,
		Address:    rec.Address,
		Title:      rec.Title,
		Locale:     rec.Locale,
		CreatedAt:  rec.CreatedAt.UTC(),
	}
}

func mapOutboxErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, outbox.ErrInvalid) {
		return fmt.Errorf("%w: %w", billing.ErrInvalid, err)
	}
	return err
}

func normalizeAuditSource(src billing.LogSource) billing.LogSource {
	if src == billing.LogSourceCLI || src == billing.LogSourceConsole {
		return src
	}
	return billing.LogSourceAPI
}

func afterField(v any) history.FieldChange {
	raw, _ := json.Marshal(v)
	return history.FieldChange{After: raw}
}
