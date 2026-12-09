package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/network"
)

// Options configures a PostgreSQL network Store.
type Options struct {
	// Schema is the sibling PostgreSQL schema (default: network.DefaultSchema).
	Schema string
	// Vault deletes stored network payment-method tokens during card removal
	// and GDPR profile purge. Optional when vault-backed removals are not used.
	Vault network.VaultProvider
	// Now provides the current time (default: time.Now).
	Now func() time.Time
}

// Store persists deployment-global network profiles, addresses, vaulted
// payment methods, per-merchant links, and provisioned merchant methods inside
// the configured <schema>_network sibling schema.
type Store struct {
	pool        *pgxpool.Pool
	schema      string
	schemaIdent string
	vault       network.VaultProvider
	nowFn       func() time.Time
}

var _ network.Store = (*Store)(nil)

// NewStore builds a Store over a host-owned PostgreSQL pool.
func NewStore(pool *pgxpool.Pool, opts Options) (*Store, error) {
	if pool == nil {
		return nil, errors.New("network/postgres: pool is required")
	}
	schema, ident, err := normalizeSchema(opts.Schema)
	if err != nil {
		return nil, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Store{
		pool:        pool,
		schema:      schema,
		schemaIdent: ident,
		vault:       opts.Vault,
		nowFn:       nowFn,
	}, nil
}

// Schema returns the PostgreSQL schema this Store targets.
func (s *Store) Schema() string { return s.schema }

func (s *Store) now() time.Time { return s.nowFn().UTC().Truncate(time.Microsecond) }

func (s *Store) q(tmpl string) string {
	return strings.ReplaceAll(tmpl, schemaPlaceholder, s.schemaIdent)
}

var last4Pattern = regexp.MustCompile(`^[0-9]{4}$`)

// ---------------------------------------------------------------------------
// Profile CRUD
// ---------------------------------------------------------------------------

// GetOrCreateClaimedProfile returns the claimed profile for (Issuer, TenantID, Subject),
// creating it if absent. A previously deleted profile for the same subject is
// reactivated with fresh contact fields; a currently deleting profile returns
// network.ErrProfileDeleting.
func (s *Store) GetOrCreateClaimedProfile(ctx context.Context, in network.ClaimedProfileInput) (network.Profile, error) {
	issuer := strings.TrimSpace(in.Issuer)
	if issuer == "" || in.TenantID == uuid.Nil || in.Subject == uuid.Nil {
		return network.Profile{}, fmt.Errorf("%w: issuer, tenant_id, and subject are required", network.ErrInvalid)
	}
	email := normalizeEmail(in.Email)
	phone := strings.TrimSpace(in.Phone)
	fullName := strings.TrimSpace(in.FullName)
	termsVersion := strings.TrimSpace(in.TermsVersion)
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Profile{}, err
	}
	defer tx.Rollback(ctx)

	newID := uuid.New()
	_, err = tx.Exec(ctx, s.q(`
		INSERT INTO {{schema}}.profiles (
			id, issuer, tenant_id, subject, email, phone, full_name,
			terms_version, claimed_at, status, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, NULLIF($5, ''), NULLIF($6, ''), NULLIF($7, ''),
			NULLIF($8, ''), $9, 'active', $9, $9
		)
		ON CONFLICT (issuer, tenant_id, subject) WHERE subject IS NOT NULL DO NOTHING
	`), newID, issuer, in.TenantID, in.Subject, email, phone, fullName, termsVersion, now)
	if err != nil {
		return network.Profile{}, err
	}

	p, err := scanProfile(tx.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE issuer = $1 AND tenant_id = $2 AND subject = $3
		FOR UPDATE
	`), issuer, in.TenantID, in.Subject))
	if err != nil {
		return network.Profile{}, err
	}
	switch p.Status {
	case network.ProfileStatusDeleting:
		return network.Profile{}, network.ErrProfileDeleting
	case network.ProfileStatusDeleted:
		p, err = scanProfile(tx.QueryRow(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET email = NULLIF($2, ''),
				phone = NULLIF($3, ''),
				full_name = NULLIF($4, ''),
				terms_version = COALESCE(NULLIF($5, ''), terms_version),
				claimed_at = $6,
				status = 'active',
				updated_at = $6
			WHERE id = $1
			RETURNING `+profileColumns),
			p.ID.UUID(), email, phone, fullName, termsVersion, now,
		))
		if err != nil {
			return network.Profile{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Profile{}, err
	}
	return p, nil
}

// GetOrCreateUnclaimedGuest returns or creates an unclaimed guest profile keyed
// by (Issuer, TenantID, lower(Email)). Saved addresses and payment methods are
// refused until the profile is claimed via ClaimGuestProfile.
func (s *Store) GetOrCreateUnclaimedGuest(ctx context.Context, in network.UnclaimedGuestInput) (network.Profile, error) {
	issuer := strings.TrimSpace(in.Issuer)
	email := normalizeEmail(in.Email)
	if issuer == "" || in.TenantID == uuid.Nil || email == "" {
		return network.Profile{}, fmt.Errorf("%w: issuer, tenant_id, and email are required", network.ErrInvalid)
	}
	phone := strings.TrimSpace(in.Phone)
	fullName := strings.TrimSpace(in.FullName)
	termsVersion := strings.TrimSpace(in.TermsVersion)
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Profile{}, err
	}
	defer tx.Rollback(ctx)

	newID := uuid.New()
	_, err = tx.Exec(ctx, s.q(`
		INSERT INTO {{schema}}.profiles (
			id, issuer, tenant_id, subject, email, phone, full_name,
			terms_version, claimed_at, status, created_at, updated_at
		) VALUES (
			$1, $2, $3, NULL, $4, NULLIF($5, ''), NULLIF($6, ''),
			NULLIF($7, ''), NULL, 'active', $8, $8
		)
		ON CONFLICT (issuer, tenant_id, lower(email)) WHERE claimed_at IS NULL AND email IS NOT NULL DO NOTHING
	`), newID, issuer, in.TenantID, email, phone, fullName, termsVersion, now)
	if err != nil {
		return network.Profile{}, err
	}

	p, err := scanProfile(tx.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE issuer = $1 AND tenant_id = $2 AND claimed_at IS NULL AND lower(email) = lower($3)
		FOR UPDATE
	`), issuer, in.TenantID, email))
	if err != nil {
		return network.Profile{}, err
	}
	switch p.Status {
	case network.ProfileStatusDeleting:
		return network.Profile{}, network.ErrProfileDeleting
	case network.ProfileStatusDeleted:
		p, err = scanProfile(tx.QueryRow(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET phone = NULLIF($2, ''),
				full_name = NULLIF($3, ''),
				terms_version = COALESCE(NULLIF($4, ''), terms_version),
				status = 'active',
				updated_at = $5
			WHERE id = $1
			RETURNING `+profileColumns),
			p.ID.UUID(), phone, fullName, termsVersion, now,
		))
		if err != nil {
			return network.Profile{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Profile{}, err
	}
	return p, nil
}

// ClaimGuestProfile explicitly binds a verified (Issuer, TenantID, Subject)
// identity to an unclaimed guest profile matching Email (or ProfileID).
func (s *Store) ClaimGuestProfile(ctx context.Context, in network.ClaimGuestProfileInput) (network.Profile, error) {
	issuer := strings.TrimSpace(in.Issuer)
	email := normalizeEmail(in.Email)
	if issuer == "" || in.TenantID == uuid.Nil || in.Subject == uuid.Nil {
		return network.Profile{}, fmt.Errorf("%w: issuer, tenant_id, and subject are required", network.ErrInvalid)
	}
	if in.ProfileID.IsZero() && email == "" {
		return network.Profile{}, fmt.Errorf("%w: profile_id or email is required to claim a guest profile", network.ErrInvalid)
	}
	termsVersion := strings.TrimSpace(in.TermsVersion)
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Profile{}, err
	}
	defer tx.Rollback(ctx)

	var p network.Profile
	if !in.ProfileID.IsZero() {
		p, err = scanProfile(tx.QueryRow(ctx, s.q(`
			SELECT `+profileColumns+`
			FROM {{schema}}.profiles
			WHERE id = $1 AND issuer = $2 AND tenant_id = $3
			FOR UPDATE
		`), in.ProfileID.UUID(), issuer, in.TenantID))
	} else {
		p, err = scanProfile(tx.QueryRow(ctx, s.q(`
			SELECT `+profileColumns+`
			FROM {{schema}}.profiles
			WHERE issuer = $1 AND tenant_id = $2 AND claimed_at IS NULL AND lower(email) = lower($3)
			FOR UPDATE
		`), issuer, in.TenantID, email))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Profile{}, network.ErrNotFound
	}
	if err != nil {
		return network.Profile{}, err
	}
	if p.Claimed() {
		return network.Profile{}, fmt.Errorf("%w: profile is already claimed", network.ErrConflict)
	}
	if email != "" && strings.ToLower(p.Email) != email {
		return network.Profile{}, fmt.Errorf("%w: email does not match unclaimed profile", network.ErrConflict)
	}
	if err := checkProfileActiveStatus(p.Status); err != nil {
		return network.Profile{}, err
	}

	var existingID uuid.UUID
	err = tx.QueryRow(ctx, s.q(`
		SELECT id FROM {{schema}}.profiles
		WHERE issuer = $1 AND tenant_id = $2 AND subject = $3
	`), issuer, in.TenantID, in.Subject).Scan(&existingID)
	if err == nil {
		return network.Profile{}, fmt.Errorf("%w: subject already has a claimed profile", network.ErrConflict)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return network.Profile{}, err
	}

	claimed, err := scanProfile(tx.QueryRow(ctx, s.q(`
		UPDATE {{schema}}.profiles
		SET subject = $2,
			claimed_at = $3,
			terms_version = COALESCE(NULLIF($4, ''), terms_version),
			updated_at = $3
		WHERE id = $1
		RETURNING `+profileColumns),
		p.ID.UUID(), in.Subject, now, termsVersion,
	))
	if err != nil {
		if isUniqueViolation(err) {
			return network.Profile{}, fmt.Errorf("%w: subject already has a claimed profile", network.ErrConflict)
		}
		return network.Profile{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Profile{}, err
	}
	return claimed, nil
}

// GetProfile loads a profile by ID.
func (s *Store) GetProfile(ctx context.Context, id network.ProfileID) (network.Profile, error) {
	if id.IsZero() {
		return network.Profile{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}
	p, err := scanProfile(s.pool.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE id = $1
	`), id.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Profile{}, network.ErrNotFound
	}
	return p, err
}

// UpdateProfile updates contact metadata on an active profile.
func (s *Store) UpdateProfile(ctx context.Context, id network.ProfileID, params network.UpdateProfileParams) (network.Profile, error) {
	if id.IsZero() {
		return network.Profile{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Profile{}, err
	}
	defer tx.Rollback(ctx)

	p, err := scanProfile(tx.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE id = $1
		FOR UPDATE
	`), id.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Profile{}, network.ErrNotFound
	}
	if err != nil {
		return network.Profile{}, err
	}
	if err := checkProfileActiveStatus(p.Status); err != nil {
		return network.Profile{}, err
	}

	email := p.Email
	if params.Email != nil {
		email = normalizeEmail(*params.Email)
	}
	phone := p.Phone
	if params.Phone != nil {
		phone = strings.TrimSpace(*params.Phone)
	}
	fullName := p.FullName
	if params.FullName != nil {
		fullName = strings.TrimSpace(*params.FullName)
	}
	termsVersion := p.TermsVersion
	if params.TermsVersion != nil {
		termsVersion = strings.TrimSpace(*params.TermsVersion)
	}

	updated, err := scanProfile(tx.QueryRow(ctx, s.q(`
		UPDATE {{schema}}.profiles
		SET email = NULLIF($2, ''),
			phone = NULLIF($3, ''),
			full_name = NULLIF($4, ''),
			terms_version = NULLIF($5, ''),
			updated_at = $6
		WHERE id = $1
		RETURNING `+profileColumns),
		id.UUID(), email, phone, fullName, termsVersion, now,
	))
	if err != nil {
		if isUniqueViolation(err) {
			return network.Profile{}, fmt.Errorf("%w: email already in use by an unclaimed profile", network.ErrConflict)
		}
		return network.Profile{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Profile{}, err
	}
	return updated, nil
}

// ---------------------------------------------------------------------------
// Address CRUD (strictly requires claimed profile)
// ---------------------------------------------------------------------------

// ListAddresses returns all saved addresses for a claimed profile alongside
// its default address pointer.
func (s *Store) ListAddresses(ctx context.Context, profileID network.ProfileID) (network.AddressList, error) {
	if profileID.IsZero() {
		return network.AddressList{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.AddressList{}, err
	}
	defer tx.Rollback(ctx)

	p, err := s.requireClaimedProfileTx(ctx, tx, profileID, false)
	if err != nil {
		return network.AddressList{}, err
	}

	rows, err := tx.Query(ctx, s.q(`
		SELECT `+addressColumns+`
		FROM {{schema}}.addresses
		WHERE profile_id = $1
		ORDER BY created_at ASC, id ASC
	`), profileID.UUID())
	if err != nil {
		return network.AddressList{}, err
	}
	defer rows.Close()

	items := []network.Address{}
	for rows.Next() {
		addr, err := scanAddress(rows)
		if err != nil {
			return network.AddressList{}, err
		}
		addr.Default = p.DefaultAddressID != nil && *p.DefaultAddressID == addr.ID
		items = append(items, addr)
	}
	if err := rows.Err(); err != nil {
		return network.AddressList{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.AddressList{}, err
	}
	return network.AddressList{
		Items:            items,
		DefaultAddressID: p.DefaultAddressID,
	}, nil
}

// GetAddress returns one saved address owned by a claimed profile.
func (s *Store) GetAddress(ctx context.Context, profileID network.ProfileID, addressID network.AddressID) (network.Address, error) {
	if profileID.IsZero() || addressID.IsZero() {
		return network.Address{}, fmt.Errorf("%w: profile_id and address_id are required", network.ErrInvalid)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Address{}, err
	}
	defer tx.Rollback(ctx)

	p, err := s.requireClaimedProfileTx(ctx, tx, profileID, false)
	if err != nil {
		return network.Address{}, err
	}
	addr, err := scanAddress(tx.QueryRow(ctx, s.q(`
		SELECT `+addressColumns+`
		FROM {{schema}}.addresses
		WHERE profile_id = $1 AND id = $2
	`), profileID.UUID(), addressID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Address{}, network.ErrNotFound
	}
	if err != nil {
		return network.Address{}, err
	}
	addr.Default = p.DefaultAddressID != nil && *p.DefaultAddressID == addr.ID
	if err := tx.Commit(ctx); err != nil {
		return network.Address{}, err
	}
	return addr, nil
}

// CreateAddress saves a validated address on a claimed profile. The first
// address (or SetDefault: true) becomes default_address_id. Enforces the cap of
// network.MaxAddressesPerProfile (50).
func (s *Store) CreateAddress(ctx context.Context, profileID network.ProfileID, params network.CreateAddressParams) (network.Address, error) {
	if profileID.IsZero() {
		return network.Address{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}
	normAddr, err := network.NormalizeAddress(params.Address)
	if err != nil {
		return network.Address{}, err
	}
	label, err := cleanShortField(params.Label, "label", 64)
	if err != nil {
		return network.Address{}, err
	}
	recipientName, err := cleanShortField(params.RecipientName, "recipient_name", 255)
	if err != nil {
		return network.Address{}, err
	}
	phone, err := cleanShortField(params.Phone, "phone", 64)
	if err != nil {
		return network.Address{}, err
	}
	addrJSON, err := marshalBillingAddress(normAddr)
	if err != nil {
		return network.Address{}, err
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Address{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := s.requireClaimedProfileTx(ctx, tx, profileID, true); err != nil {
		return network.Address{}, err
	}

	var count int
	if err := tx.QueryRow(ctx, s.q(`
		SELECT count(*) FROM {{schema}}.addresses WHERE profile_id = $1
	`), profileID.UUID()).Scan(&count); err != nil {
		return network.Address{}, err
	}
	if count >= network.MaxAddressesPerProfile {
		return network.Address{}, network.ErrAddressLimitReached
	}

	addrID := uuid.New()
	addr, err := scanAddress(tx.QueryRow(ctx, s.q(`
		INSERT INTO {{schema}}.addresses (
			profile_id, id, label, recipient_name, phone, address, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7, $7)
		RETURNING `+addressColumns),
		profileID.UUID(), addrID, label, recipientName, phone, addrJSON, now,
	))
	if err != nil {
		return network.Address{}, err
	}

	if count == 0 || params.SetDefault {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET default_address_id = $2, updated_at = $3
			WHERE id = $1
		`), profileID.UUID(), addrID, now); err != nil {
			return network.Address{}, err
		}
		addr.Default = true
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Address{}, err
	}
	return addr, nil
}

// UpdateAddress updates a saved address belonging to profileID.
func (s *Store) UpdateAddress(ctx context.Context, profileID network.ProfileID, addressID network.AddressID, params network.UpdateAddressParams) (network.Address, error) {
	if profileID.IsZero() || addressID.IsZero() {
		return network.Address{}, fmt.Errorf("%w: profile_id and address_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.Address{}, err
	}
	defer tx.Rollback(ctx)

	p, err := s.requireClaimedProfileTx(ctx, tx, profileID, true)
	if err != nil {
		return network.Address{}, err
	}

	existing, err := scanAddress(tx.QueryRow(ctx, s.q(`
		SELECT `+addressColumns+`
		FROM {{schema}}.addresses
		WHERE profile_id = $1 AND id = $2
		FOR UPDATE
	`), profileID.UUID(), addressID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Address{}, network.ErrNotFound
	}
	if err != nil {
		return network.Address{}, err
	}

	label := existing.Label
	if params.Label != nil {
		label, err = cleanShortField(*params.Label, "label", 64)
		if err != nil {
			return network.Address{}, err
		}
	}
	recipientName := existing.RecipientName
	if params.RecipientName != nil {
		recipientName, err = cleanShortField(*params.RecipientName, "recipient_name", 255)
		if err != nil {
			return network.Address{}, err
		}
	}
	phone := existing.Phone
	if params.Phone != nil {
		phone, err = cleanShortField(*params.Phone, "phone", 64)
		if err != nil {
			return network.Address{}, err
		}
	}
	addrVal := existing.Address
	if params.Address != nil {
		addrVal, err = network.NormalizeAddress(*params.Address)
		if err != nil {
			return network.Address{}, err
		}
	}
	addrJSON, err := marshalBillingAddress(addrVal)
	if err != nil {
		return network.Address{}, err
	}

	updated, err := scanAddress(tx.QueryRow(ctx, s.q(`
		UPDATE {{schema}}.addresses
		SET label = $3,
			recipient_name = $4,
			phone = $5,
			address = $6::jsonb,
			updated_at = $7
		WHERE profile_id = $1 AND id = $2
		RETURNING `+addressColumns),
		profileID.UUID(), addressID.UUID(), label, recipientName, phone, addrJSON, now,
	))
	if err != nil {
		return network.Address{}, err
	}

	if params.SetDefault != nil && *params.SetDefault {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET default_address_id = $2, updated_at = $3
			WHERE id = $1
		`), profileID.UUID(), addressID.UUID(), now); err != nil {
			return network.Address{}, err
		}
		updated.Default = true
	} else {
		updated.Default = p.DefaultAddressID != nil && *p.DefaultAddressID == updated.ID
	}

	if err := tx.Commit(ctx); err != nil {
		return network.Address{}, err
	}
	return updated, nil
}

// DeleteAddress deletes a saved address owned by profileID. Deleting the default
// address clears profiles.default_address_id via the deferrable composite FK.
func (s *Store) DeleteAddress(ctx context.Context, profileID network.ProfileID, addressID network.AddressID) error {
	if profileID.IsZero() || addressID.IsZero() {
		return fmt.Errorf("%w: profile_id and address_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	p, err := s.requireClaimedProfileTx(ctx, tx, profileID, true)
	if err != nil {
		return err
	}

	tag, err := tx.Exec(ctx, s.q(`
		DELETE FROM {{schema}}.addresses
		WHERE profile_id = $1 AND id = $2
	`), profileID.UUID(), addressID.UUID())
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return network.ErrNotFound
	}
	if p.DefaultAddressID != nil && *p.DefaultAddressID == addressID {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET updated_at = $2
			WHERE id = $1
		`), profileID.UUID(), now); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// SetDefaultAddress points profileID.default_address_id at addressID.
func (s *Store) SetDefaultAddress(ctx context.Context, profileID network.ProfileID, addressID network.AddressID) error {
	if profileID.IsZero() || addressID.IsZero() {
		return fmt.Errorf("%w: profile_id and address_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := s.requireClaimedProfileTx(ctx, tx, profileID, true); err != nil {
		return err
	}

	var exists bool
	if err := tx.QueryRow(ctx, s.q(`
		SELECT EXISTS (
			SELECT 1 FROM {{schema}}.addresses
			WHERE profile_id = $1 AND id = $2
		)
	`), profileID.UUID(), addressID.UUID()).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return network.ErrNotFound
	}

	if _, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.profiles
		SET default_address_id = $2, updated_at = $3
		WHERE id = $1
	`), profileID.UUID(), addressID.UUID(), now); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// ---------------------------------------------------------------------------
// PaymentMethod & ProvisionedMethod CRUD (strictly requires claimed profile)
// ---------------------------------------------------------------------------

// ListPaymentMethods lists non-removed payment methods for a claimed profile
// alongside its default payment method pointer.
func (s *Store) ListPaymentMethods(ctx context.Context, profileID network.ProfileID) (network.PaymentMethodList, error) {
	if profileID.IsZero() {
		return network.PaymentMethodList{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.PaymentMethodList{}, err
	}
	defer tx.Rollback(ctx)

	p, err := s.requireClaimedProfileTx(ctx, tx, profileID, false)
	if err != nil {
		return network.PaymentMethodList{}, err
	}

	rows, err := tx.Query(ctx, s.q(`
		SELECT `+paymentMethodColumns+`
		FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND status <> 'removed'
		ORDER BY created_at ASC, id ASC
	`), profileID.UUID())
	if err != nil {
		return network.PaymentMethodList{}, err
	}
	defer rows.Close()

	items := []network.PaymentMethod{}
	for rows.Next() {
		pm, err := scanPaymentMethod(rows)
		if err != nil {
			return network.PaymentMethodList{}, err
		}
		pm.Default = p.DefaultPaymentMethodID != nil && *p.DefaultPaymentMethodID == pm.ID
		items = append(items, pm)
	}
	if err := rows.Err(); err != nil {
		return network.PaymentMethodList{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.PaymentMethodList{}, err
	}
	return network.PaymentMethodList{
		Items:                  items,
		DefaultPaymentMethodID: p.DefaultPaymentMethodID,
	}, nil
}

// GetPaymentMethod loads a single payment method belonging to profileID (including removed rows).
func (s *Store) GetPaymentMethod(ctx context.Context, profileID network.ProfileID, pmID network.PaymentMethodID) (network.PaymentMethod, error) {
	if profileID.IsZero() || pmID.IsZero() {
		return network.PaymentMethod{}, fmt.Errorf("%w: profile_id and payment_method_id are required", network.ErrInvalid)
	}
	pm, err := scanPaymentMethod(s.pool.QueryRow(ctx, s.q(`
		SELECT `+paymentMethodColumns+`
		FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND id = $2
	`), profileID.UUID(), pmID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.PaymentMethod{}, network.ErrNotFound
	}
	if err != nil {
		return network.PaymentMethod{}, err
	}
	var isDefault bool
	if err := s.pool.QueryRow(ctx, s.q(`
		SELECT COALESCE(default_payment_method_id = $2, false)
		FROM {{schema}}.profiles
		WHERE id = $1
	`), profileID.UUID(), pmID.UUID()).Scan(&isDefault); err == nil {
		pm.Default = isDefault
	}
	return pm, nil
}

// SavePaymentMethod stores a vaulted payment method for a claimed profile.
// The first saved card (or SetDefault: true) becomes default_payment_method_id.
func (s *Store) SavePaymentMethod(ctx context.Context, profileID network.ProfileID, params network.SavePaymentMethodParams) (network.PaymentMethod, error) {
	if profileID.IsZero() {
		return network.PaymentMethod{}, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}
	vaultNamespace := strings.TrimSpace(params.VaultNamespace)
	vaultTokenRef := strings.TrimSpace(params.VaultTokenRef)
	if vaultNamespace == "" || vaultTokenRef == "" {
		return network.PaymentMethod{}, fmt.Errorf("%w: vault_namespace and vault_token_ref are required", network.ErrInvalid)
	}
	cardLast4 := strings.TrimSpace(params.CardLast4)
	if cardLast4 != "" && !last4Pattern.MatchString(cardLast4) {
		return network.PaymentMethod{}, fmt.Errorf("%w: card_last4 must be 4 digits", network.ErrInvalid)
	}
	if params.CardExpMonth != 0 && (params.CardExpMonth < 1 || params.CardExpMonth > 12) {
		return network.PaymentMethod{}, fmt.Errorf("%w: card_exp_month must be 1..12", network.ErrInvalid)
	}
	if params.CardExpYear != 0 && (params.CardExpYear < 2000 || params.CardExpYear > 9999) {
		return network.PaymentMethod{}, fmt.Errorf("%w: card_exp_year must be 4 digits", network.ErrInvalid)
	}
	billingJSON, err := marshalBillingDetails(params.BillingDetails)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	tokenHash := sha256Hex(vaultTokenRef)
	cardBrand := strings.ToLower(strings.TrimSpace(params.CardBrand))
	fingerprint := strings.TrimSpace(params.Fingerprint)
	termsVersion := strings.TrimSpace(params.TermsVersion)
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := s.requireClaimedProfileTx(ctx, tx, profileID, true); err != nil {
		return network.PaymentMethod{}, err
	}

	var activeCount int
	if err := tx.QueryRow(ctx, s.q(`
		SELECT count(*) FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND status <> 'removed'
	`), profileID.UUID()).Scan(&activeCount); err != nil {
		return network.PaymentMethod{}, err
	}

	pmID := uuid.New()
	pm, err := scanPaymentMethod(tx.QueryRow(ctx, s.q(`
		INSERT INTO {{schema}}.payment_methods (
			profile_id, id, vault_namespace, vault_token_ref, token_ref_hash,
			card_brand, card_last4, card_exp_month, card_exp_year, fingerprint,
			billing_details, terms_version, status, created_at, removed_at
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8, $9, $10,
			$11::jsonb, $12, 'active', $13, NULL
		)
		RETURNING `+paymentMethodColumns),
		profileID.UUID(), pmID, vaultNamespace, vaultTokenRef, tokenHash,
		cardBrand, cardLast4, params.CardExpMonth, params.CardExpYear, fingerprint,
		billingJSON, termsVersion, now,
	))
	if err != nil {
		if isUniqueViolation(err) {
			return network.PaymentMethod{}, fmt.Errorf("%w: %w", network.ErrDuplicatePaymentMethod, network.ErrConflict)
		}
		return network.PaymentMethod{}, err
	}

	if activeCount == 0 || params.SetDefault {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET default_payment_method_id = $2, updated_at = $3
			WHERE id = $1
		`), profileID.UUID(), pmID, now); err != nil {
			return network.PaymentMethod{}, err
		}
		pm.Default = true
	}

	if err := tx.Commit(ctx); err != nil {
		return network.PaymentMethod{}, err
	}
	return pm, nil
}

// SetDefaultPaymentMethod sets profileID.default_payment_method_id to an active saved card.
func (s *Store) SetDefaultPaymentMethod(ctx context.Context, profileID network.ProfileID, pmID network.PaymentMethodID) error {
	if profileID.IsZero() || pmID.IsZero() {
		return fmt.Errorf("%w: profile_id and payment_method_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	if _, err := s.requireClaimedProfileTx(ctx, tx, profileID, true); err != nil {
		return err
	}

	var status string
	err = tx.QueryRow(ctx, s.q(`
		SELECT status FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND id = $2
	`), profileID.UUID(), pmID.UUID()).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return network.ErrNotFound
	}
	if err != nil {
		return err
	}
	if network.PaymentMethodStatus(status) != network.PaymentMethodStatusActive {
		return fmt.Errorf("%w: %w", network.ErrPaymentMethodNotActive, network.ErrConflict)
	}

	if _, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.profiles
		SET default_payment_method_id = $2, updated_at = $3
		WHERE id = $1
	`), profileID.UUID(), pmID.UUID(), now); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// BeginRemovePaymentMethod marks a payment method as 'removing' and clears
// profiles.default_payment_method_id if it pointed to pmID. Callers then remove
// active provisioned merchant cards and vault tokens outside any DB transaction
// before calling FinishRemovePaymentMethod.
func (s *Store) BeginRemovePaymentMethod(ctx context.Context, profileID network.ProfileID, pmID network.PaymentMethodID) (network.PaymentMethod, error) {
	if profileID.IsZero() || pmID.IsZero() {
		return network.PaymentMethod{}, fmt.Errorf("%w: profile_id and payment_method_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := s.requireClaimedProfileTx(ctx, tx, profileID, true); err != nil {
		return network.PaymentMethod{}, err
	}

	pm, err := scanPaymentMethod(tx.QueryRow(ctx, s.q(`
		SELECT `+paymentMethodColumns+`
		FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND id = $2
		FOR UPDATE
	`), profileID.UUID(), pmID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.PaymentMethod{}, network.ErrNotFound
	}
	if err != nil {
		return network.PaymentMethod{}, err
	}

	if pm.Status == network.PaymentMethodStatusRemoved {
		if err := tx.Commit(ctx); err != nil {
			return network.PaymentMethod{}, err
		}
		return pm, nil
	}

	if _, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.profiles
		SET default_payment_method_id = NULL, updated_at = $3
		WHERE id = $1 AND default_payment_method_id = $2
	`), profileID.UUID(), pmID.UUID(), now); err != nil {
		return network.PaymentMethod{}, err
	}

	if pm.Status == network.PaymentMethodStatusActive {
		pm, err = scanPaymentMethod(tx.QueryRow(ctx, s.q(`
			UPDATE {{schema}}.payment_methods
			SET status = 'removing'
			WHERE profile_id = $1 AND id = $2
			RETURNING `+paymentMethodColumns),
			profileID.UUID(), pmID.UUID(),
		))
		if err != nil {
			return network.PaymentMethod{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return network.PaymentMethod{}, err
	}
	return pm, nil
}

// FinishRemovePaymentMethod finalizes removal of a payment method by setting
// status = 'removed' and clearing vault_token_ref, token_ref_hash, and
// billing_details. Idempotent if already removed.
func (s *Store) FinishRemovePaymentMethod(ctx context.Context, profileID network.ProfileID, pmID network.PaymentMethodID) (network.PaymentMethod, error) {
	if profileID.IsZero() || pmID.IsZero() {
		return network.PaymentMethod{}, fmt.Errorf("%w: profile_id and payment_method_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	defer tx.Rollback(ctx)

	var profileStatus string
	err = tx.QueryRow(ctx, s.q(`
		SELECT status FROM {{schema}}.profiles
		WHERE id = $1
		FOR UPDATE
	`), profileID.UUID()).Scan(&profileStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return network.PaymentMethod{}, network.ErrNotFound
	}
	if err != nil {
		return network.PaymentMethod{}, err
	}

	pm, err := scanPaymentMethod(tx.QueryRow(ctx, s.q(`
		SELECT `+paymentMethodColumns+`
		FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND id = $2
		FOR UPDATE
	`), profileID.UUID(), pmID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.PaymentMethod{}, network.ErrNotFound
	}
	if err != nil {
		return network.PaymentMethod{}, err
	}

	if pm.Status == network.PaymentMethodStatusRemoved {
		if err := tx.Commit(ctx); err != nil {
			return network.PaymentMethod{}, err
		}
		return pm, nil
	}

	// Only bump profiles.updated_at when the profile is active so GDPR purge
	// late-callback timestamp comparisons are never perturbed by cleanup steps.
	if network.ProfileStatus(profileStatus) == network.ProfileStatusActive {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET default_payment_method_id = NULL, updated_at = $3
			WHERE id = $1 AND default_payment_method_id = $2
		`), profileID.UUID(), pmID.UUID(), now); err != nil {
			return network.PaymentMethod{}, err
		}
	} else {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET default_payment_method_id = NULL
			WHERE id = $1 AND default_payment_method_id = $2
		`), profileID.UUID(), pmID.UUID()); err != nil {
			return network.PaymentMethod{}, err
		}
	}

	pm, err = scanPaymentMethod(tx.QueryRow(ctx, s.q(`
		UPDATE {{schema}}.payment_methods
		SET status = 'removed',
			vault_token_ref = NULL,
			token_ref_hash = NULL,
			billing_details = NULL,
			removed_at = $3
		WHERE profile_id = $1 AND id = $2
		RETURNING `+paymentMethodColumns),
		profileID.UUID(), pmID.UUID(), now,
	))
	if err != nil {
		return network.PaymentMethod{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.PaymentMethod{}, err
	}
	return pm, nil
}

// RemovePaymentMethod orchestrates full safe removal of a single payment method
// without holding any PostgreSQL transaction across outbound calls:
// BeginRemovePaymentMethod -> remove each active provisioned method (skipping
// retired/erased rows already marked removed) -> VaultProvider.RemoveMethod ->
// FinishRemovePaymentMethod.
func (s *Store) RemovePaymentMethod(
	ctx context.Context,
	profileID network.ProfileID,
	pmID network.PaymentMethodID,
	removeCoreCard func(ctx context.Context, pm network.ProvisionedMethod) error,
) (network.PaymentMethod, error) {
	pm, err := s.BeginRemovePaymentMethod(ctx, profileID, pmID)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	if pm.Status == network.PaymentMethodStatusRemoved {
		return pm, nil
	}
	return s.completePaymentMethodRemoval(ctx, pm, removeCoreCard)
}

func (s *Store) completePaymentMethodRemoval(
	ctx context.Context,
	pm network.PaymentMethod,
	removeCoreCard func(ctx context.Context, pm network.ProvisionedMethod) error,
) (network.PaymentMethod, error) {
	activeProv, err := s.ListActiveProvisionedMethods(ctx, pm.ProfileID, pm.ID)
	if err != nil {
		return network.PaymentMethod{}, err
	}
	for _, prov := range activeProv {
		if removeCoreCard != nil {
			if err := removeCoreCard(ctx, prov); err != nil {
				return network.PaymentMethod{}, err
			}
		}
		if err := s.MarkProvisionedMethodRemoved(ctx, pm.ProfileID, pm.ID, prov.MerchantID, prov.PaymentMethodID); err != nil {
			return network.PaymentMethod{}, err
		}
	}
	if pm.VaultTokenRef != "" {
		if s.vault == nil {
			return network.PaymentMethod{}, network.ErrVaultRequired
		}
		if err := s.vault.RemoveMethod(ctx, network.RemoveMethodRequest{
			ProfileID:       pm.ProfileID,
			PaymentMethodID: pm.ID,
			VaultNamespace:  pm.VaultNamespace,
			VaultTokenRef:   pm.VaultTokenRef,
		}); err != nil {
			return network.PaymentMethod{}, err
		}
	}
	return s.FinishRemovePaymentMethod(ctx, pm.ProfileID, pm.ID)
}

// RecordProvisionedMethod records a merchant-scoped billing.PaymentMethodID
// provisioned from a network payment method. Idempotent on conflict.
func (s *Store) RecordProvisionedMethod(ctx context.Context, in network.ProvisionedMethod) (network.ProvisionedMethod, error) {
	if in.ProfileID.IsZero() || in.NetworkPaymentMethodID.IsZero() || in.MerchantID.IsZero() || in.CustomerID.IsZero() || in.PaymentMethodID.IsZero() {
		return network.ProvisionedMethod{}, fmt.Errorf("%w: all provisioned method identifiers are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.ProvisionedMethod{}, err
	}
	defer tx.Rollback(ctx)

	var status string
	err = tx.QueryRow(ctx, s.q(`
		SELECT status FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND id = $2
	`), in.ProfileID.UUID(), in.NetworkPaymentMethodID.UUID()).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return network.ProvisionedMethod{}, network.ErrNotFound
	}
	if err != nil {
		return network.ProvisionedMethod{}, err
	}
	if network.PaymentMethodStatus(status) != network.PaymentMethodStatusActive {
		return network.ProvisionedMethod{}, fmt.Errorf("%w: %w", network.ErrPaymentMethodNotActive, network.ErrConflict)
	}

	_, err = tx.Exec(ctx, s.q(`
		INSERT INTO {{schema}}.provisioned_methods (
			profile_id, network_payment_method_id, merchant_id, customer_id,
			payment_method_id, removed, created_at, removed_at
		) VALUES ($1, $2, $3, $4, $5, false, $6, NULL)
		ON CONFLICT (profile_id, network_payment_method_id, merchant_id, payment_method_id) DO NOTHING
	`), in.ProfileID.UUID(), in.NetworkPaymentMethodID.UUID(), in.MerchantID.UUID(), in.CustomerID.UUID(), in.PaymentMethodID.UUID(), now)
	if err != nil {
		return network.ProvisionedMethod{}, err
	}

	row, err := scanProvisionedMethod(tx.QueryRow(ctx, s.q(`
		SELECT `+provisionedMethodColumns+`
		FROM {{schema}}.provisioned_methods
		WHERE profile_id = $1
		  AND network_payment_method_id = $2
		  AND merchant_id = $3
		  AND payment_method_id = $4
	`), in.ProfileID.UUID(), in.NetworkPaymentMethodID.UUID(), in.MerchantID.UUID(), in.PaymentMethodID.UUID()))
	if err != nil {
		return network.ProvisionedMethod{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.ProvisionedMethod{}, err
	}
	return row, nil
}

// ListActiveProvisionedMethods lists provisioned merchant payment methods for
// a network card that have not yet been marked removed.
func (s *Store) ListActiveProvisionedMethods(ctx context.Context, profileID network.ProfileID, pmID network.PaymentMethodID) ([]network.ProvisionedMethod, error) {
	if profileID.IsZero() || pmID.IsZero() {
		return nil, fmt.Errorf("%w: profile_id and payment_method_id are required", network.ErrInvalid)
	}
	rows, err := s.pool.Query(ctx, s.q(`
		SELECT `+provisionedMethodColumns+`
		FROM {{schema}}.provisioned_methods
		WHERE profile_id = $1 AND network_payment_method_id = $2 AND NOT removed
		ORDER BY created_at ASC, merchant_id ASC, payment_method_id ASC
	`), profileID.UUID(), pmID.UUID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []network.ProvisionedMethod{}
	for rows.Next() {
		item, err := scanProvisionedMethod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MarkProvisionedMethodRemoved marks one provisioned merchant payment method as removed.
func (s *Store) MarkProvisionedMethodRemoved(
	ctx context.Context,
	profileID network.ProfileID,
	pmID network.PaymentMethodID,
	merchantID billing.MerchantID,
	corePaymentMethodID billing.PaymentMethodID,
) error {
	if profileID.IsZero() || pmID.IsZero() || merchantID.IsZero() || corePaymentMethodID.IsZero() {
		return fmt.Errorf("%w: all provisioned method identifiers are required", network.ErrInvalid)
	}
	now := s.now()
	tag, err := s.pool.Exec(ctx, s.q(`
		UPDATE {{schema}}.provisioned_methods
		SET removed = true, removed_at = COALESCE(removed_at, $5)
		WHERE profile_id = $1
		  AND network_payment_method_id = $2
		  AND merchant_id = $3
		  AND payment_method_id = $4
	`), profileID.UUID(), pmID.UUID(), merchantID.UUID(), corePaymentMethodID.UUID(), now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return network.ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Customer Links & Lifecycle
// ---------------------------------------------------------------------------

// EnsureLink idempotently returns or creates the active link between a profile
// and a merchant. When params.CustomerID is zero, a fresh random
// billing.CustomerID is minted per merchant so stores cannot correlate shoppers.
func (s *Store) EnsureLink(ctx context.Context, params network.EnsureLinkParams) (network.CustomerLink, error) {
	if params.ProfileID.IsZero() || params.MerchantID.IsZero() {
		return network.CustomerLink{}, fmt.Errorf("%w: profile_id and merchant_id are required", network.ErrInvalid)
	}
	if !params.Method.Valid() {
		return network.CustomerLink{}, fmt.Errorf("%w: invalid link method %q", network.ErrInvalid, params.Method)
	}
	termsVersion := strings.TrimSpace(params.TermsVersion)
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.CustomerLink{}, err
	}
	defer tx.Rollback(ctx)

	var status string
	err = tx.QueryRow(ctx, s.q(`
		SELECT status FROM {{schema}}.profiles
		WHERE id = $1
		FOR UPDATE
	`), params.ProfileID.UUID()).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return network.CustomerLink{}, network.ErrNotFound
	}
	if err != nil {
		return network.CustomerLink{}, err
	}
	if err := checkProfileActiveStatus(network.ProfileStatus(status)); err != nil {
		return network.CustomerLink{}, err
	}

	existing, err := scanCustomerLink(tx.QueryRow(ctx, s.q(`
		SELECT `+customerLinkColumns+`
		FROM {{schema}}.customer_links
		WHERE profile_id = $1 AND merchant_id = $2 AND status = 'active'
	`), params.ProfileID.UUID(), params.MerchantID.UUID()))
	if err == nil {
		if err := tx.Commit(ctx); err != nil {
			return network.CustomerLink{}, err
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return network.CustomerLink{}, err
	}

	customerID := params.CustomerID
	if customerID.IsZero() {
		customerID = billing.CustomerID(uuid.New())
	}

	link, err := scanCustomerLink(tx.QueryRow(ctx, s.q(`
		INSERT INTO {{schema}}.customer_links (
			id, profile_id, merchant_id, customer_id, method,
			terms_version, status, linked_at, revoked_at, revoked_by
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, 'active', $7, NULL, NULL
		)
		RETURNING `+customerLinkColumns),
		uuid.New(), params.ProfileID.UUID(), params.MerchantID.UUID(), customerID.UUID(), string(params.Method),
		termsVersion, now,
	))
	if err != nil {
		if isUniqueViolation(err) {
			return network.CustomerLink{}, fmt.Errorf("%w: merchant customer is already linked", network.ErrConflict)
		}
		return network.CustomerLink{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.CustomerLink{}, err
	}
	return link, nil
}

// ListActiveLinks returns all active merchant links owned by profileID.
func (s *Store) ListActiveLinks(ctx context.Context, profileID network.ProfileID) ([]network.CustomerLink, error) {
	if profileID.IsZero() {
		return nil, fmt.Errorf("%w: profile_id is required", network.ErrInvalid)
	}
	rows, err := s.pool.Query(ctx, s.q(`
		SELECT `+customerLinkColumns+`
		FROM {{schema}}.customer_links
		WHERE profile_id = $1 AND status = 'active'
		ORDER BY linked_at ASC, id ASC
	`), profileID.UUID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []network.CustomerLink{}
	for rows.Next() {
		link, err := scanCustomerLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetActiveLink returns the active link between profileID and merchantID.
func (s *Store) GetActiveLink(ctx context.Context, profileID network.ProfileID, merchantID billing.MerchantID) (network.CustomerLink, error) {
	if profileID.IsZero() || merchantID.IsZero() {
		return network.CustomerLink{}, fmt.Errorf("%w: profile_id and merchant_id are required", network.ErrInvalid)
	}
	link, err := scanCustomerLink(s.pool.QueryRow(ctx, s.q(`
		SELECT `+customerLinkColumns+`
		FROM {{schema}}.customer_links
		WHERE profile_id = $1 AND merchant_id = $2 AND status = 'active'
	`), profileID.UUID(), merchantID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.CustomerLink{}, network.ErrNotFound
	}
	return link, err
}

// GetLink returns a single link owned by profileID.
func (s *Store) GetLink(ctx context.Context, profileID network.ProfileID, linkID network.LinkID) (network.CustomerLink, error) {
	if profileID.IsZero() || linkID.IsZero() {
		return network.CustomerLink{}, fmt.Errorf("%w: profile_id and link_id are required", network.ErrInvalid)
	}
	link, err := scanCustomerLink(s.pool.QueryRow(ctx, s.q(`
		SELECT `+customerLinkColumns+`
		FROM {{schema}}.customer_links
		WHERE profile_id = $1 AND id = $2
	`), profileID.UUID(), linkID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.CustomerLink{}, network.ErrNotFound
	}
	return link, err
}

// RevokeLink revokes a single link owned by profileID. Idempotent if already revoked.
func (s *Store) RevokeLink(ctx context.Context, profileID network.ProfileID, linkID network.LinkID, revokedBy network.LinkRevokedBy) (network.CustomerLink, error) {
	if profileID.IsZero() || linkID.IsZero() {
		return network.CustomerLink{}, fmt.Errorf("%w: profile_id and link_id are required", network.ErrInvalid)
	}
	if !revokedBy.Valid() {
		return network.CustomerLink{}, fmt.Errorf("%w: invalid revoked_by %q", network.ErrInvalid, revokedBy)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.CustomerLink{}, err
	}
	defer tx.Rollback(ctx)

	link, err := scanCustomerLink(tx.QueryRow(ctx, s.q(`
		SELECT `+customerLinkColumns+`
		FROM {{schema}}.customer_links
		WHERE profile_id = $1 AND id = $2
		FOR UPDATE
	`), profileID.UUID(), linkID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.CustomerLink{}, network.ErrNotFound
	}
	if err != nil {
		return network.CustomerLink{}, err
	}

	if link.Status == network.LinkStatusRevoked {
		if err := tx.Commit(ctx); err != nil {
			return network.CustomerLink{}, err
		}
		return link, nil
	}

	link, err = scanCustomerLink(tx.QueryRow(ctx, s.q(`
		UPDATE {{schema}}.customer_links
		SET status = 'revoked', revoked_at = $3, revoked_by = $4
		WHERE profile_id = $1 AND id = $2
		RETURNING `+customerLinkColumns),
		profileID.UUID(), linkID.UUID(), now, string(revokedBy),
	))
	if err != nil {
		return network.CustomerLink{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.CustomerLink{}, err
	}
	return link, nil
}

// HandleMerchantRetired atomically revokes every active link for merchantID
// (revoked_by='merchant_left') AND marks every provisioned_methods row for
// merchantID as removed=true so subsequent card removals and GDPR profile
// purges never attempt to call a retired merchant.
func (s *Store) HandleMerchantRetired(ctx context.Context, merchantID billing.MerchantID) (network.MerchantRetirementResult, error) {
	if merchantID.IsZero() {
		return network.MerchantRetirementResult{}, fmt.Errorf("%w: merchant_id is required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.MerchantRetirementResult{}, err
	}
	defer tx.Rollback(ctx)

	linkTag, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.customer_links
		SET status = 'revoked', revoked_at = $2, revoked_by = 'merchant_left'
		WHERE merchant_id = $1 AND status = 'active'
	`), merchantID.UUID(), now)
	if err != nil {
		return network.MerchantRetirementResult{}, err
	}

	provTag, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.provisioned_methods
		SET removed = true, removed_at = $2
		WHERE merchant_id = $1 AND NOT removed
	`), merchantID.UUID(), now)
	if err != nil {
		return network.MerchantRetirementResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.MerchantRetirementResult{}, err
	}
	return network.MerchantRetirementResult{
		LinksRevoked:                    linkTag.RowsAffected(),
		ProvisionedMethodsMarkedRemoved: provTag.RowsAffected(),
	}, nil
}

// HandleMerchantCustomerErased atomically revokes the active link for
// (merchantID, customerID) (revoked_by='merchant_erased') and marks its
// provisioned_methods rows removed=true without affecting any other merchant.
func (s *Store) HandleMerchantCustomerErased(ctx context.Context, merchantID billing.MerchantID, customerID billing.CustomerID) (network.CustomerErasureResult, error) {
	if merchantID.IsZero() || customerID.IsZero() {
		return network.CustomerErasureResult{}, fmt.Errorf("%w: merchant_id and customer_id are required", network.ErrInvalid)
	}
	now := s.now()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return network.CustomerErasureResult{}, err
	}
	defer tx.Rollback(ctx)

	linkTag, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.customer_links
		SET status = 'revoked', revoked_at = $3, revoked_by = 'merchant_erased'
		WHERE merchant_id = $1 AND customer_id = $2 AND status = 'active'
	`), merchantID.UUID(), customerID.UUID(), now)
	if err != nil {
		return network.CustomerErasureResult{}, err
	}

	provTag, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.provisioned_methods
		SET removed = true, removed_at = $3
		WHERE merchant_id = $1 AND customer_id = $2 AND NOT removed
	`), merchantID.UUID(), customerID.UUID(), now)
	if err != nil {
		return network.CustomerErasureResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return network.CustomerErasureResult{}, err
	}
	return network.CustomerErasureResult{
		LinksRevoked:                    linkTag.RowsAffected(),
		ProvisionedMethodsMarkedRemoved: provTag.RowsAffected(),
	}, nil
}

// PurgeProfile performs an idempotent, late-callback-safe GDPR purge of all
// profile data created at or before deletedAt:
//   - Removes active provisioned cards (skipping rows already marked removed by
//     merchant retirement or merchant customer erasure) via removeCoreCard outside
//     any DB transaction.
//   - Deletes stored vault tokens via Options.Vault outside any DB transaction
//     and transitions pre-deletion payment methods to 'removed' (clearing
//     vault_token_ref, token_ref_hash, and billing_details).
//   - Revokes pre-deletion links (linked_at <= deletedAt, revoked_by='account_deleted').
//   - Deletes pre-deletion addresses (created_at <= deletedAt).
//   - Scrubs profile PII and sets status='deleted' only when no newer activity
//     exists after deletedAt, preserving newer rows on late callbacks.
func (s *Store) PurgeProfile(
	ctx context.Context,
	profileID network.ProfileID,
	deletedAt time.Time,
	removeCoreCard func(ctx context.Context, pm network.ProvisionedMethod) error,
) error {
	if profileID.IsZero() || deletedAt.IsZero() {
		return fmt.Errorf("%w: profile_id and deleted_at are required", network.ErrInvalid)
	}
	deletedAt = deletedAt.UTC().Truncate(time.Microsecond)

	// Phase 1: short TX to lock profile, mark 'deleting' if no newer activity,
	// and collect pre-deletion payment methods that still need removal.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	p, err := scanProfile(tx.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE id = $1
		FOR UPDATE
	`), profileID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.ErrNotFound
	}
	if err != nil {
		return err
	}

	hasNewer, err := s.hasActivityAfterTx(ctx, tx, profileID, deletedAt)
	if err != nil {
		return err
	}
	if !hasNewer && p.Status == network.ProfileStatusActive {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET status = 'deleting'
			WHERE id = $1
		`), profileID.UUID()); err != nil {
			return err
		}
	}

	rows, err := tx.Query(ctx, s.q(`
		SELECT `+paymentMethodColumns+`
		FROM {{schema}}.payment_methods
		WHERE profile_id = $1 AND created_at <= $2 AND status <> 'removed'
		ORDER BY created_at ASC, id ASC
		FOR UPDATE
	`), profileID.UUID(), deletedAt)
	if err != nil {
		return err
	}
	var toRemove []network.PaymentMethod
	for rows.Next() {
		pm, err := scanPaymentMethod(rows)
		if err != nil {
			rows.Close()
			return err
		}
		toRemove = append(toRemove, pm)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for i, pm := range toRemove {
		if pm.Status == network.PaymentMethodStatusActive {
			updated, err := scanPaymentMethod(tx.QueryRow(ctx, s.q(`
				UPDATE {{schema}}.payment_methods
				SET status = 'removing'
				WHERE profile_id = $1 AND id = $2
				RETURNING `+paymentMethodColumns),
				profileID.UUID(), pm.ID.UUID(),
			))
			if err != nil {
				return err
			}
			toRemove[i] = updated
		}
		if p.DefaultPaymentMethodID != nil && *p.DefaultPaymentMethodID == pm.ID {
			if _, err := tx.Exec(ctx, s.q(`
				UPDATE {{schema}}.profiles
				SET default_payment_method_id = NULL
				WHERE id = $1 AND default_payment_method_id = $2
			`), profileID.UUID(), pm.ID.UUID()); err != nil {
				return err
			}
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	// Phase 2: remove active provisioned merchant cards and vault tokens outside any TX.
	for _, pm := range toRemove {
		if _, err := s.completePaymentMethodRemoval(ctx, pm, removeCoreCard); err != nil {
			return err
		}
	}

	// Phase 3: short atomic TX to revoke pre-deletion links, delete pre-deletion
	// addresses, and scrub profile PII unless newer post-deletion rows exist.
	tx, err = s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	p, err = scanProfile(tx.QueryRow(ctx, s.q(`
		SELECT `+profileColumns+`
		FROM {{schema}}.profiles
		WHERE id = $1
		FOR UPDATE
	`), profileID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.ErrNotFound
	}
	if err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, s.q(`
		UPDATE {{schema}}.customer_links
		SET status = 'revoked', revoked_at = $2, revoked_by = 'account_deleted'
		WHERE profile_id = $1 AND status = 'active' AND linked_at <= $2
	`), profileID.UUID(), deletedAt); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, s.q(`
		DELETE FROM {{schema}}.addresses
		WHERE profile_id = $1 AND created_at <= $2
	`), profileID.UUID(), deletedAt); err != nil {
		return err
	}

	hasNewer, err = s.hasActivityAfterTx(ctx, tx, profileID, deletedAt)
	if err != nil {
		return err
	}
	if !hasNewer {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET email = NULL,
				phone = NULL,
				full_name = NULL,
				default_address_id = NULL,
				default_payment_method_id = NULL,
				status = 'deleted',
				updated_at = $2
			WHERE id = $1
		`), profileID.UUID(), deletedAt); err != nil {
			return err
		}
	} else if p.Status == network.ProfileStatusDeleting {
		if _, err := tx.Exec(ctx, s.q(`
			UPDATE {{schema}}.profiles
			SET status = 'active'
			WHERE id = $1
		`), profileID.UUID()); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func (s *Store) hasActivityAfterTx(ctx context.Context, tx pgx.Tx, profileID network.ProfileID, cutoff time.Time) (bool, error) {
	var hasNewer bool
	err := tx.QueryRow(ctx, s.q(`
		SELECT (
			EXISTS (SELECT 1 FROM {{schema}}.profiles WHERE id = $1 AND updated_at > $2)
			OR EXISTS (SELECT 1 FROM {{schema}}.addresses WHERE profile_id = $1 AND created_at > $2)
			OR EXISTS (SELECT 1 FROM {{schema}}.payment_methods WHERE profile_id = $1 AND created_at > $2)
			OR EXISTS (SELECT 1 FROM {{schema}}.customer_links WHERE profile_id = $1 AND linked_at > $2)
		)
	`), profileID.UUID(), cutoff).Scan(&hasNewer)
	return hasNewer, err
}

// ---------------------------------------------------------------------------
// Internal helpers & scanners
// ---------------------------------------------------------------------------

func (s *Store) requireClaimedProfileTx(ctx context.Context, tx pgx.Tx, profileID network.ProfileID, forUpdate bool) (network.Profile, error) {
	query := s.q(`SELECT ` + profileColumns + ` FROM {{schema}}.profiles WHERE id = $1`)
	if forUpdate {
		query += ` FOR UPDATE`
	}
	p, err := scanProfile(tx.QueryRow(ctx, query, profileID.UUID()))
	if errors.Is(err, pgx.ErrNoRows) {
		return network.Profile{}, network.ErrNotFound
	}
	if err != nil {
		return network.Profile{}, err
	}
	if err := checkProfileActiveStatus(p.Status); err != nil {
		return network.Profile{}, err
	}
	if !p.Claimed() {
		return network.Profile{}, network.ErrProfileUnclaimed
	}
	return p, nil
}

func checkProfileActiveStatus(status network.ProfileStatus) error {
	switch status {
	case network.ProfileStatusActive:
		return nil
	case network.ProfileStatusDeleting:
		return network.ErrProfileDeleting
	case network.ProfileStatusDeleted:
		return network.ErrProfileDeleted
	default:
		return fmt.Errorf("%w: unexpected profile status %q", network.ErrConflict, status)
	}
}

const profileColumns = `
	id, issuer, tenant_id, subject, email, phone, full_name,
	default_address_id, default_payment_method_id, terms_version,
	claimed_at, status, created_at, updated_at
`

const addressColumns = `
	profile_id, id, label, recipient_name, phone, address, created_at, updated_at
`

const paymentMethodColumns = `
	profile_id, id, vault_namespace, vault_token_ref,
	card_brand, card_last4, card_exp_month, card_exp_year, fingerprint,
	billing_details, terms_version, status, created_at, removed_at
`

const customerLinkColumns = `
	id, profile_id, merchant_id, customer_id, method,
	terms_version, status, linked_at, revoked_at, revoked_by
`

const provisionedMethodColumns = `
	profile_id, network_payment_method_id, merchant_id, customer_id,
	payment_method_id, removed, created_at, removed_at
`

func scanProfile(row pgx.Row) (network.Profile, error) {
	var (
		id           uuid.UUID
		issuer       string
		tenantID     uuid.UUID
		subject      *uuid.UUID
		email        *string
		phone        *string
		fullName     *string
		defaultAddr  *uuid.UUID
		defaultPM    *uuid.UUID
		termsVersion *string
		claimedAt    *time.Time
		status       string
		createdAt    time.Time
		updatedAt    time.Time
	)
	if err := row.Scan(
		&id, &issuer, &tenantID, &subject, &email, &phone, &fullName,
		&defaultAddr, &defaultPM, &termsVersion,
		&claimedAt, &status, &createdAt, &updatedAt,
	); err != nil {
		return network.Profile{}, err
	}
	p := network.Profile{
		ID:           network.ProfileID(id),
		Issuer:       issuer,
		TenantID:     tenantID,
		Subject:      subject,
		Email:        derefString(email),
		Phone:        derefString(phone),
		FullName:     derefString(fullName),
		TermsVersion: derefString(termsVersion),
		ClaimedAt:    claimedAt,
		Status:       network.ProfileStatus(status),
		CreatedAt:    createdAt.UTC(),
		UpdatedAt:    updatedAt.UTC(),
	}
	if defaultAddr != nil {
		aid := network.AddressID(*defaultAddr)
		p.DefaultAddressID = &aid
	}
	if defaultPM != nil {
		pmid := network.PaymentMethodID(*defaultPM)
		p.DefaultPaymentMethodID = &pmid
	}
	return p, nil
}

func scanAddress(row pgx.Row) (network.Address, error) {
	var (
		profileID     uuid.UUID
		id            uuid.UUID
		label         string
		recipientName string
		phone         string
		addrRaw       []byte
		createdAt     time.Time
		updatedAt     time.Time
	)
	if err := row.Scan(&profileID, &id, &label, &recipientName, &phone, &addrRaw, &createdAt, &updatedAt); err != nil {
		return network.Address{}, err
	}
	var addr billing.BillingAddress
	if err := json.Unmarshal(addrRaw, &addr); err != nil {
		return network.Address{}, fmt.Errorf("network/postgres: decode address json: %w", err)
	}
	return network.Address{
		ID:            network.AddressID(id),
		ProfileID:     network.ProfileID(profileID),
		Label:         label,
		RecipientName: recipientName,
		Phone:         phone,
		Address:       addr,
		CreatedAt:     createdAt.UTC(),
		UpdatedAt:     updatedAt.UTC(),
	}, nil
}

func scanPaymentMethod(row pgx.Row) (network.PaymentMethod, error) {
	var (
		profileID      uuid.UUID
		id             uuid.UUID
		vaultNamespace string
		vaultTokenRef  *string
		cardBrand      string
		cardLast4      string
		cardExpMonth   int16
		cardExpYear    int16
		fingerprint    string
		billingRaw     []byte
		termsVersion   string
		status         string
		createdAt      time.Time
		removedAt      *time.Time
	)
	if err := row.Scan(
		&profileID, &id, &vaultNamespace, &vaultTokenRef,
		&cardBrand, &cardLast4, &cardExpMonth, &cardExpYear, &fingerprint,
		&billingRaw, &termsVersion, &status, &createdAt, &removedAt,
	); err != nil {
		return network.PaymentMethod{}, err
	}
	var details *billing.BillingDetails
	if len(billingRaw) > 0 {
		var d billing.BillingDetails
		if err := json.Unmarshal(billingRaw, &d); err != nil {
			return network.PaymentMethod{}, fmt.Errorf("network/postgres: decode billing_details json: %w", err)
		}
		if d != (billing.BillingDetails{}) {
			details = &d
		}
	}
	return network.PaymentMethod{
		ID:             network.PaymentMethodID(id),
		ProfileID:      network.ProfileID(profileID),
		VaultNamespace: vaultNamespace,
		VaultTokenRef:  derefString(vaultTokenRef),
		CardBrand:      cardBrand,
		CardLast4:      cardLast4,
		CardExpMonth:   int(cardExpMonth),
		CardExpYear:    int(cardExpYear),
		Fingerprint:    fingerprint,
		BillingDetails: details,
		TermsVersion:   termsVersion,
		Status:         network.PaymentMethodStatus(status),
		CreatedAt:      createdAt.UTC(),
		RemovedAt:      removedAt,
	}, nil
}

func scanCustomerLink(row pgx.Row) (network.CustomerLink, error) {
	var (
		id           uuid.UUID
		profileID    uuid.UUID
		merchantID   uuid.UUID
		customerID   uuid.UUID
		method       string
		termsVersion string
		status       string
		linkedAt     time.Time
		revokedAt    *time.Time
		revokedBy    *string
	)
	if err := row.Scan(
		&id, &profileID, &merchantID, &customerID, &method,
		&termsVersion, &status, &linkedAt, &revokedAt, &revokedBy,
	); err != nil {
		return network.CustomerLink{}, err
	}
	return network.CustomerLink{
		ID:           network.LinkID(id),
		ProfileID:    network.ProfileID(profileID),
		MerchantID:   billing.MerchantID(merchantID),
		CustomerID:   billing.CustomerID(customerID),
		Method:       network.LinkMethod(method),
		TermsVersion: termsVersion,
		Status:       network.LinkStatus(status),
		LinkedAt:     linkedAt.UTC(),
		RevokedAt:    revokedAt,
		RevokedBy:    network.LinkRevokedBy(derefString(revokedBy)),
	}, nil
}

func scanProvisionedMethod(row pgx.Row) (network.ProvisionedMethod, error) {
	var (
		profileID       uuid.UUID
		networkPMID     uuid.UUID
		merchantID      uuid.UUID
		customerID      uuid.UUID
		paymentMethodID uuid.UUID
		removed         bool
		createdAt       time.Time
		removedAt       *time.Time
	)
	if err := row.Scan(
		&profileID, &networkPMID, &merchantID, &customerID,
		&paymentMethodID, &removed, &createdAt, &removedAt,
	); err != nil {
		return network.ProvisionedMethod{}, err
	}
	return network.ProvisionedMethod{
		ProfileID:              network.ProfileID(profileID),
		NetworkPaymentMethodID: network.PaymentMethodID(networkPMID),
		MerchantID:             billing.MerchantID(merchantID),
		CustomerID:             billing.CustomerID(customerID),
		PaymentMethodID:        billing.PaymentMethodID(paymentMethodID),
		Removed:                removed,
		CreatedAt:              createdAt.UTC(),
		RemovedAt:              removedAt,
	}, nil
}

type storedAddressJSON struct {
	Line1      *string `json:"line1,omitempty"`
	Line2      *string `json:"line2,omitempty"`
	City       *string `json:"city,omitempty"`
	State      *string `json:"state,omitempty"`
	PostalCode *string `json:"postal_code,omitempty"`
	Country    *string `json:"country,omitempty"`
}

func marshalBillingAddress(a billing.BillingAddress) ([]byte, error) {
	return json.Marshal(storedAddressJSON{
		Line1:      a.Line1,
		Line2:      a.Line2,
		City:       a.City,
		State:      a.State,
		PostalCode: a.PostalCode,
		Country:    a.Country,
	})
}

func marshalBillingDetails(d *billing.BillingDetails) ([]byte, error) {
	if d == nil {
		return []byte(`{}`), nil
	}
	return json.Marshal(d)
}

func normalizeEmail(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func cleanShortField(s, field string, maxLen int) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return "", fmt.Errorf("%w: %s contains invalid characters", network.ErrInvalid, field)
	}
	if utf8.RuneCountInString(s) > maxLen {
		return "", fmt.Errorf("%w: %s exceeds %d characters", network.ErrInvalid, field, maxLen)
	}
	return s, nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
