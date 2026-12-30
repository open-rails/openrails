package merchants

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchantdocs"
)

// OpenRails owns merchant names: merchants.slug is the name of every live
// merchant, unique among them. A rename changes it; the former name resolves
// nothing and is free to claim.

var errRetryRenameLock = errors.New("merchants: retry rename lock")

// Rename gives an active merchant (and its active paired twin book, if any) a
// new name; renaming to its own name changes nothing.
func (s *Service) Rename(ctx context.Context, id billing.MerchantID, name string, policy config.NamingPolicy) (*Merchant, error) {
	return s.rename(ctx, id, name, policy, false, nil)
}

// RenameChecked is Rename for a user-initiated test-book rename: under the
// row lock it verifies the test book's pairing still matches expectedPaired
// (returning billing.ErrConflict otherwise) so a concurrent pairing cannot let
// a test-book-only owner rename a live book.
func (s *Service) RenameChecked(ctx context.Context, id billing.MerchantID, name string, policy config.NamingPolicy, expectedPaired *billing.MerchantID) (*Merchant, error) {
	return s.rename(ctx, id, name, policy, true, expectedPaired)
}

func (s *Service) rename(ctx context.Context, id billing.MerchantID, name string, policy config.NamingPolicy, checkPaired bool, expectedPaired *billing.MerchantID) (*Merchant, error) {
	name = normalizeSlug(name)
	if err := billing.ValidateMerchantSlug(name); err != nil {
		return nil, fmt.Errorf("%w: %w", billing.ErrInvalidMerchantName, err)
	}
	if !policy.Enabled {
		return nil, billing.ErrRenamesDisabled
	}
	var err error
	for attempt := range 2 {
		err = s.pool.MerchantTx(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			rows, err := q.LockMerchantPairForRename(ctx, id.UUID())
			if err != nil {
				return err
			}
			updates, retry, err := planRename(id, name, rows, checkPaired, expectedPaired, attempt == 0)
			if err != nil {
				return err
			}
			if retry {
				return errRetryRenameLock
			}
			for _, rowID := range updates {
				if err := q.RenameMerchant(ctx, gen.RenameMerchantParams{ID: rowID, Slug: name}); err != nil {
					return err
				}
			}
			return nil
		})
		if !errors.Is(err, errRetryRenameLock) {
			break
		}
	}
	if err != nil {
		return nil, nameClaimError(err)
	}
	return s.Get(ctx, id)
}

// planRename picks the active rows to rename from LockMerchantPairForRename's
// locked set. Row locks are already held in ascending id order; updates run
// live-before-test so concurrent claims for the same slug cannot deadlock on
// the (slug, environment) unique index.
func planRename(
	id billing.MerchantID,
	name string,
	rows []gen.LockMerchantPairForRenameRow,
	checkPaired bool,
	expectedPaired *billing.MerchantID,
	canRetry bool,
) (updates []uuid.UUID, retry bool, err error) {
	var target *gen.LockMerchantPairForRenameRow
	for i := range rows {
		if rows[i].ID == id.UUID() {
			target = &rows[i]
			break
		}
	}
	if target == nil {
		return nil, false, billing.ErrMerchantNotFound
	}
	targetPaired := pairedMerchantID(target.PairedMerchantID)
	isTestBook := billing.MerchantEnvironment(target.Environment) == billing.MerchantEnvironmentTest
	if checkPaired && isTestBook && !sameMerchantIDPtr(expectedPaired, targetPaired) {
		return nil, false, fmt.Errorf("%w: merchant %s pairing changed during rename", billing.ErrConflict, id)
	}
	var paired *gen.LockMerchantPairForRenameRow
	if target.PairedMerchantID != nil {
		for i := range rows {
			if rows[i].ID == *target.PairedMerchantID {
				paired = &rows[i]
				break
			}
		}
		if paired == nil {
			if canRetry {
				return nil, true, nil
			}
			if checkPaired && isTestBook && expectedPaired != nil {
				return nil, false, fmt.Errorf("%w: paired live merchant %s is no longer active", billing.ErrConflict, *expectedPaired)
			}
		}
	}
	first, second := target, paired
	if paired != nil && isTestBook {
		first, second = paired, target
	}
	if first.Slug != name {
		updates = append(updates, first.ID)
	}
	if second != nil && second.Slug != name {
		updates = append(updates, second.ID)
	}
	return updates, false, nil
}

func sameMerchantIDPtr(a, b *billing.MerchantID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// GetBySlug resolves an active merchant's current name. A bare "<slug>"
// resolves the live book; "<slug>:test" or "<slug>:live" selects that
// environment explicitly.
func (s *Service) GetBySlug(ctx context.Context, name string) (*Merchant, error) {
	slug, env, _, err := billing.ParseMerchantSelector(name)
	if err != nil {
		return nil, billing.ErrMerchantNotFound
	}
	return s.GetBySlugAndEnvironment(ctx, slug, env)
}

// GetBySlugAndEnvironment resolves an active merchant by slug and environment.
func (s *Service) GetBySlugAndEnvironment(ctx context.Context, name string, env billing.MerchantEnvironment) (*Merchant, error) {
	name = normalizeSlug(name)
	normalized, err := billing.NormalizeMerchantEnvironment(env)
	if err != nil {
		return nil, billing.ErrMerchantNotFound
	}
	row, err := s.database.Gen(ctx).GetLiveMerchantBySlugAndEnvironment(ctx, gen.GetLiveMerchantBySlugAndEnvironmentParams{
		Slug:        name,
		Environment: string(normalized),
	})
	return toMerchant(row.ID, row.Slug, row.Status, row.PermissionGroupID, row.Environment, row.PairedMerchantID, err)
}

// ListByGroups returns the live merchants bound to the given AuthKit groups,
// ordered by name.
func (s *Service) ListByGroups(ctx context.Context, groupIDs []string) ([]DirectoryRef, error) {
	if len(groupIDs) == 0 {
		return nil, nil
	}
	rows, err := s.database.Gen(ctx).ListLiveMerchantsByGroupIDs(ctx, groupIDs)
	if err != nil {
		return nil, err
	}
	var out []DirectoryRef
	for _, row := range rows {
		out = append(out, DirectoryRef{
			ID:               billing.MerchantID(row.ID),
			Slug:             row.Slug,
			Environment:      billing.MerchantEnvironment(row.Environment),
			PairedMerchantID: pairedMerchantID(row.PairedMerchantID),
			DisplayName:      s.DisplayName(ctx, billing.MerchantID(row.ID)),
			GroupID:          row.GroupID,
		})
	}
	return out, nil
}

// DisplayName is the display name the merchant's configuration sets; "" when
// it sets none or cannot be read now.
func (s *Service) DisplayName(ctx context.Context, id billing.MerchantID) string {
	if s == nil || s.config == nil {
		return ""
	}
	set, err := s.config.Get(ctx, id)
	if err != nil {
		return ""
	}
	return set.Merchant.Value.DisplayName
}

// SetDisplayName sets the merchant document's display name; "" is a no-op.
// A manifest's merchants take theirs from the manifest.
func (s *Service) SetDisplayName(ctx context.Context, id billing.MerchantID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	if err := s.CheckDisplayNameWritable(); err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		set, err := s.config.Reload(ctx, id)
		if err != nil {
			return err
		}
		doc := set.Merchant.Value
		if doc.DisplayName == name {
			return nil
		}
		doc.DisplayName = name
		_, err = s.config.PutMerchant(ctx, id, doc, set.Merchant.Revision)
		if errors.Is(err, merchantdocs.ErrRevisionMismatch) {
			if attempt >= 2 {
				return ErrRevisionMismatch
			}
			continue
		}
		return err
	}
}

// CheckDisplayNameWritable checks whether the configured source accepts name writes.
func (s *Service) CheckDisplayNameWritable() error {
	if s == nil || s.config == nil {
		return errors.New("merchants: merchant configuration unavailable")
	}
	if !s.config.Writable() {
		return ErrConfigReadOnly
	}
	return nil
}

// nameClaimError maps the live-name index to its refusal.
func nameClaimError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "merchants_slug_key" {
		return fmt.Errorf("%w: %w", billing.ErrMerchantNameTaken, err)
	}
	return err
}

// MerchantSettings is the merchant document's display name and settings: the
// configuration a database handle reads through (db.MerchantConfig).
func (s *Service) MerchantSettings(ctx context.Context, id billing.MerchantID) (string, billing.MerchantSettings, error) {
	if s == nil || s.config == nil {
		return "", billing.MerchantSettings{}, errors.New("merchants: merchant configuration unavailable")
	}
	return s.config.MerchantSettings(ctx, id)
}

// StoredCurrencies are the units the merchant's document declares in its
// file or Vault now (db.MerchantConfig).
func (s *Service) StoredCurrencies(ctx context.Context, id billing.MerchantID) ([]billing.PricingUnit, error) {
	if s == nil || s.config == nil {
		return nil, errors.New("merchants: merchant configuration unavailable")
	}
	return s.config.StoredCurrencies(ctx, id)
}

// MerchantMessages is the messages document the merchant serves
// (db.MerchantConfig).
func (s *Service) MerchantMessages(ctx context.Context, id billing.MerchantID) (billing.MessageSettings, error) {
	if s == nil || s.config == nil {
		return billing.MessageSettings{}, errors.New("merchants: merchant configuration unavailable")
	}
	return s.config.MerchantMessages(ctx, id)
}

// MerchantNotifications is where the merchant document sends its customers'
// notices (db.MerchantConfig).
func (s *Service) MerchantNotifications(ctx context.Context, id billing.MerchantID) (*billing.NotificationsConfig, error) {
	if s == nil || s.config == nil {
		return nil, errors.New("merchants: merchant configuration unavailable")
	}
	return s.config.MerchantNotifications(ctx, id)
}

// MerchantEventNotices is where the merchant document tells its host of new
// events (db.MerchantConfig).
func (s *Service) MerchantEventNotices(ctx context.Context, id billing.MerchantID) (*billing.EventNoticesConfig, error) {
	if s == nil || s.config == nil {
		return nil, errors.New("merchants: merchant configuration unavailable")
	}
	return s.config.MerchantEventNotices(ctx, id)
}

// LoadMerchantConfig loads the merchant's configuration unless it has loaded
// (db.MerchantConfig).
func (s *Service) LoadMerchantConfig(ctx context.Context, id billing.MerchantID) error {
	if s == nil || s.config == nil {
		return nil
	}
	_, err := s.config.Get(ctx, id)
	return err
}

// Of is the merchants service bound to d as its merchant configuration; nil
// when none is.
func Of(d *db.DB) *Service {
	s, _ := d.MerchantConfig().(*Service)
	return s
}
