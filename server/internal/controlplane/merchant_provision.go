package controlplane

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/iam"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchants"
)

const pairedTestBookBackfillAdvisoryLock = int64(734252042137425)

type provisionStore interface {
	Claim(ctx context.Context, slug string, env billing.MerchantEnvironment, ownerUserID, displayName string) (*merchants.Merchant, error)
	Get(ctx context.Context, id billing.MerchantID) (*merchants.Merchant, error)
	GetBySlugAndEnvironment(ctx context.Context, slug string, env billing.MerchantEnvironment) (*merchants.Merchant, error)
	Create(ctx context.Context, slug string, env billing.MerchantEnvironment, ownerUserID string, extraMembers []iam.GroupMember) (*merchants.Merchant, error)
	Pair(ctx context.Context, first, second billing.MerchantID) error
	LiveGroupUserMembers(ctx context.Context, groupID string) ([]iam.GroupMember, error)
	ListUnpairedLiveMerchantIDs(ctx context.Context) ([]billing.MerchantID, error)
	LockBackfill(ctx context.Context) (func(), error)
	CopyDisplayName(ctx context.Context, from, to billing.MerchantID) error
}

type controlPlaneProvisionStore struct {
	c *ControlPlane
}

func (s controlPlaneProvisionStore) Get(ctx context.Context, id billing.MerchantID) (*merchants.Merchant, error) {
	directory, err := s.c.directory()
	if err != nil {
		return nil, err
	}
	return directory.Get(ctx, id)
}

func (s controlPlaneProvisionStore) GetBySlugAndEnvironment(ctx context.Context, slug string, env billing.MerchantEnvironment) (*merchants.Merchant, error) {
	directory, err := s.c.directory()
	if err != nil {
		return nil, err
	}
	return directory.GetBySlugAndEnvironment(ctx, slug, env)
}

func (s controlPlaneProvisionStore) Claim(ctx context.Context, slug string, env billing.MerchantEnvironment, ownerUserID, displayName string) (*merchants.Merchant, error) {
	var claim []byte
	if displayName != "" && ownerUserID != "" {
		claim = provisionClaim(slug, env, ownerUserID, displayName)
	}
	release, err := s.c.AdmitMerchantCreation(ctx, slug, ownerUserID)
	if err != nil {
		return nil, err
	}
	defer release()
	return s.c.createMerchant(ctx, slug, env, ownerUserID, nil, false, claim)
}

func (s controlPlaneProvisionStore) Create(ctx context.Context, slug string, env billing.MerchantEnvironment, ownerUserID string, extraMembers []iam.GroupMember) (*merchants.Merchant, error) {
	var prepare func(context.Context, pgx.Tx, iam.GroupRef) error
	if len(extraMembers) > 0 {
		prepare = func(ctx context.Context, tx pgx.Tx, group iam.GroupRef) error {
			for _, member := range extraMembers {
				if _, err := s.c.client.InTx(tx).EnsureUserRole(ctx, group, iam.UserByID(member.Subject.ID), member.Role); err != nil {
					return fmt.Errorf("controlplane: mirror member %s role %s onto group %s: %w", member.Subject.ID, member.Role, group.ID(), err)
				}
			}
			return nil
		}
	}
	return s.c.createMerchant(ctx, slug, env, ownerUserID, prepare, false, nil)
}

func (s controlPlaneProvisionStore) Pair(ctx context.Context, first, second billing.MerchantID) error {
	directory, err := s.c.directory()
	if err != nil {
		return err
	}
	return directory.Pair(ctx, first, second)
}

func (s controlPlaneProvisionStore) LiveGroupUserMembers(ctx context.Context, groupID string) ([]iam.GroupMember, error) {
	if s.c == nil || s.c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return nil, nil
	}
	var out []iam.GroupMember
	for member, err := range iam.All(func(p iam.PageRequest) (iam.ListPage[iam.GroupMember], error) {
		return s.c.client.Groups().Members(ctx, iam.GroupByID(groupID), iam.MemberQuery{
			Kinds:    []iam.SubjectKind{iam.SubjectKindUser},
			LiveOnly: true,
			Page:     p,
		})
	}) {
		if errors.Is(err, iam.ErrGroupNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("controlplane: list live group %s members: %w", groupID, err)
		}
		if member.Subject.Kind == iam.SubjectKindUser && strings.TrimSpace(member.Subject.ID) != "" {
			out = append(out, member)
		}
	}
	return out, nil
}

func (s controlPlaneProvisionStore) ListUnpairedLiveMerchantIDs(ctx context.Context) ([]billing.MerchantID, error) {
	if s.c == nil || s.c.pool == nil {
		return nil, ErrNoControlPlane
	}
	ids, err := gen.New(s.c.pool).ListUnpairedGroupBoundLiveMerchantIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list unpaired live merchants: %w", err)
	}
	out := make([]billing.MerchantID, len(ids))
	for i, id := range ids {
		out[i] = billing.MerchantID(id)
	}
	return out, nil
}

func (s controlPlaneProvisionStore) LockBackfill(ctx context.Context) (func(), error) {
	acquire, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := s.c.ConnectSession(acquire)
	if err != nil {
		return nil, fmt.Errorf("controlplane: connect backfill lock session: %w", err)
	}
	release := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := conn.Close(cleanup); err != nil && s.c.Log != nil {
			s.c.Log.WarnContext(ctx, "controlplane: close backfill advisory-lock session failed", logx.Err(err))
		}
	}
	if err := gen.New(conn).LockMerchantManifestBootstrap(acquire, pairedTestBookBackfillAdvisoryLock); err != nil { //openrails:session conn is a session dialed for the lock
		release()
		return nil, fmt.Errorf("controlplane: acquire backfill advisory lock: %w", err)
	}
	return release, nil
}

func (s controlPlaneProvisionStore) CopyDisplayName(ctx context.Context, from, to billing.MerchantID) error {
	directory, err := s.c.directory()
	if err != nil {
		return err
	}
	if directory.Config() == nil || !directory.Config().Writable() {
		return nil
	}
	name := strings.TrimSpace(directory.DisplayName(ctx, from))
	if name == "" {
		return nil
	}
	return directory.SetDisplayName(ctx, to, name)
}

func (c *ControlPlane) provisionStore() provisionStore {
	return controlPlaneProvisionStore{c: c}
}

// createMerchantGroup creates merchant mid's AuthKit group, keyed by mid and
// owned by ownerUserID when set, inside tx. It is idempotent: the group of a
// merchant that already has one is returned unchanged.
func (c *ControlPlane) createMerchantGroup(ctx context.Context, tx pgx.Tx, mid billing.MerchantID, ownerUserID string) (iam.GroupRef, error) {
	g := iam.NewGroup{ID: mid.String(), Persona: MerchantType}
	if owner := strings.TrimSpace(ownerUserID); owner != "" {
		s := iam.UserSubject(owner)
		g.Owner = &s
	}
	group, err := c.client.InTx(tx).CreateGroup(ctx, g)
	if err != nil {
		return iam.GroupRef{}, fmt.Errorf("controlplane: create merchant group for %s: %w", mid, err)
	}
	return iam.GroupByID(group.ID), nil
}

// CreateMerchant claims name for a new live merchant bound to a new AuthKit
// group, owned by ownerUserID when set. The group, prepare's AuthKit writes
// (done with client.InTx(tx)) and the merchant row commit together: a name
// that cannot be claimed (ErrMerchantNameTaken) leaves nothing behind.
func (c *ControlPlane) CreateMerchant(ctx context.Context, name, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, billing.MerchantEnvironmentLive, ownerUserID, prepare, false, nil)
}

// CreateMerchantIn claims (name, environment) for a new merchant bound to a
// new AuthKit group, owned by ownerUserID when set.
func (c *ControlPlane) CreateMerchantIn(ctx context.Context, name string, environment billing.MerchantEnvironment, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, environment, ownerUserID, prepare, false, nil)
}

// CreateManifestMerchant is CreateMerchant for the standalone merchant
// manifest: ownerless, and recorded as the manifest's in the same transaction,
// so no crash leaves a manifest merchant the manifest would not bind.
func (c *ControlPlane) CreateManifestMerchant(ctx context.Context, name string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, billing.MerchantEnvironmentLive, "", prepare, true, nil)
}

// CreateManifestMerchantIn is CreateManifestMerchant for an explicit book
// environment (live or test).
func (c *ControlPlane) CreateManifestMerchantIn(ctx context.Context, name string, environment billing.MerchantEnvironment, prepare func(context.Context, pgx.Tx, iam.GroupRef) error) (*merchants.Merchant, error) {
	return c.createMerchant(ctx, name, environment, "", prepare, true, nil)
}

func (c *ControlPlane) createMerchant(ctx context.Context, name string, environment billing.MerchantEnvironment, ownerUserID string, prepare func(context.Context, pgx.Tx, iam.GroupRef) error, manifest bool, claim []byte) (*merchants.Merchant, error) {
	if c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	env, err := billing.NormalizeMerchantEnvironment(environment)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", billing.ErrInvalid, err)
	}
	directory, err := c.directory()
	if err != nil {
		return nil, err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	mid := billing.MerchantID(id)
	m, err := directory.Provision(ctx, merchants.ProvisionRequest{ID: mid, Slug: name, Environment: env, PermissionGroupID: mid.String(), ManifestBound: manifest, ProvisionClaim: claim}, func(ctx context.Context, tx pgx.Tx) error {
		group, err := c.createMerchantGroup(ctx, tx, mid, ownerUserID)
		if err != nil || prepare == nil {
			return err
		}
		return prepare(ctx, tx, group)
	})
	if err != nil {
		return nil, err
	}
	otherEnv := billing.MerchantEnvironmentTest
	if env == billing.MerchantEnvironmentTest {
		otherEnv = billing.MerchantEnvironmentLive
	}
	if twin, twinErr := directory.GetBySlugAndEnvironment(ctx, m.Slug, otherEnv); twinErr == nil && twin != nil && twin.ID != m.ID {
		if pairErr := directory.Pair(ctx, m.ID, twin.ID); pairErr == nil {
			if refreshed, getErr := directory.Get(ctx, m.ID); getErr == nil {
				return refreshed, nil
			}
		}
	}
	return m, nil
}

// ProvisionMerchant claims a merchant or resolves an existing one, then ensures
// its test book and finishes naming the books for the original claim.
func (c *ControlPlane) ProvisionMerchant(ctx context.Context, req billing.ProvisionMerchantParams) (*merchants.Merchant, bool, error) {
	slug := billing.NormalizeMerchantSlug(req.Slug)
	if err := billing.ValidateMerchantSlug(slug); err != nil {
		return nil, false, fmt.Errorf("%w: %w", billing.ErrInvalidMerchantSlug, err)
	}
	if c == nil || c.Core() == nil {
		return nil, false, ErrNoControlPlane
	}
	owner := strings.TrimSpace(req.OwnerUserID)
	name := strings.TrimSpace(req.DisplayName)
	if name != "" {
		if owner == "" && req.OwnerUserID != "" {
			return nil, false, fmt.Errorf("%w: owner user ID is blank", billing.ErrInvalid)
		}
		directory, err := c.directory()
		if err != nil {
			return nil, false, err
		}
		if err := directory.CheckDisplayNameWritable(); err != nil {
			return nil, false, fmt.Errorf("control plane provision %q: display name: %w", slug, err)
		}
	}
	m, created, err := provisionMerchantIn(ctx, c.provisionStore(), slug, req.Environment, owner, name)
	if err == nil && name != "" {
		err = c.finishProvisionNames(ctx, m, owner, name)
	}
	if err != nil {
		return nil, false, fmt.Errorf("control plane provision %q: %w", slug, err)
	}
	return m, created, nil
}

func provisionClaim(slug string, env billing.MerchantEnvironment, owner, name string) []byte {
	claim := sha256.Sum256(fmt.Appendf(nil, "%q %q %q %q", slug, env, owner, name))
	return claim[:]
}

func (c *ControlPlane) finishProvisionNames(ctx context.Context, m *merchants.Merchant, owner, name string) error {
	q := gen.New(c.pool)
	if owner != "" {
		match := gen.MatchesMerchantProvisionClaimParams{
			ID: m.ID.UUID(), Slug: m.Slug,
			Claim: provisionClaim(m.Slug, m.Environment, owner, name),
		}
		matches, err := q.MatchesMerchantProvisionClaim(ctx, match)
		if err != nil || !matches {
			return err
		}
		conn, err := c.ConnectSession(ctx)
		if err != nil {
			return err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			_ = conn.Close(cleanup)
		}()
		acquire, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = gen.New(conn).LockMerchantProvisionClaim(acquire, m.ID.UUID()) //openrails:session conn is a session dialed for the lock
		cancel()
		if err != nil {
			return err
		}
		matches, err = q.MatchesMerchantProvisionClaim(ctx, match)
		if err != nil || !matches {
			return err
		}
		owns, err := c.holdsMerchantOwner(ctx, m.PermissionGroupID, owner)
		if err != nil || !owns {
			return err
		}
	}
	directory, err := c.directory()
	if err != nil {
		return err
	}
	if err := directory.SetDisplayName(ctx, m.ID, name); err != nil {
		return fmt.Errorf("display name: %w", err)
	}
	if m.Environment == billing.MerchantEnvironmentLive && m.PairedMerchantID != nil {
		if err := directory.SetDisplayName(ctx, *m.PairedMerchantID, name); err != nil {
			return fmt.Errorf("test display name: %w", err)
		}
	}
	if owner != "" {
		return q.FinishMerchantProvisionClaim(ctx, m.ID.UUID())
	}
	return nil
}

// EnsurePairedTestBook idempotently ensures an active group-bound live merchant
// has a paired test book. When ownerUserID is empty, any existing user members
// of live's AuthKit group are mirrored onto a newly created test book so owners
// and staff keep access across environments.
func (c *ControlPlane) EnsurePairedTestBook(ctx context.Context, live *merchants.Merchant, ownerUserID string) (*merchants.Merchant, bool, error) {
	if c == nil || c.Core() == nil {
		return nil, false, ErrNoControlPlane
	}
	return ensurePairedTestBook(ctx, c.provisionStore(), live, ownerUserID)
}

// ReconcilePairedTestBooks backfills paired test books for any existing active
// group-bound live merchants that do not yet have one. It is fast when every
// live merchant is already paired, idempotent, safe across multi-replica boot
// via a session advisory lock, and leaves existing test-only or paired books
// untouched.
func (c *ControlPlane) ReconcilePairedTestBooks(ctx context.Context) (int, error) {
	if c == nil || c.Core() == nil || c.pool == nil {
		return 0, ErrNoControlPlane
	}
	return reconcilePairedTestBooks(ctx, c.provisionStore(), c.Log)
}

func provisionMerchantIn(ctx context.Context, store provisionStore, name string, environment billing.MerchantEnvironment, ownerUserID, displayName string) (*merchants.Merchant, bool, error) {
	env, err := billing.NormalizeMerchantEnvironment(environment)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", billing.ErrInvalid, err)
	}
	m, err := store.GetBySlugAndEnvironment(ctx, name, env)
	created := false
	if errors.Is(err, billing.ErrMerchantNotFound) {
		if env == billing.MerchantEnvironmentLive {
			// Refuse before committing a new live book if an active test book for
			// the same slug is already paired to another (e.g. soft-deleted) merchant.
			twin, twinErr := store.GetBySlugAndEnvironment(ctx, name, billing.MerchantEnvironmentTest)
			switch {
			case twinErr == nil && twin != nil && twin.PairedMerchantID != nil:
				return nil, false, fmt.Errorf("%w: test book %s for %q is already paired to %s", billing.ErrConflict, twin.ID, name, twin.PairedMerchantID)
			case twinErr != nil && !errors.Is(twinErr, billing.ErrMerchantNotFound):
				return nil, false, twinErr
			}
		}
		m, err = store.Claim(ctx, name, env, ownerUserID, displayName)
		if errors.Is(err, billing.ErrMerchantNameTaken) {
			// A concurrent claim won the name; report it as existing.
			m, err = store.GetBySlugAndEnvironment(ctx, name, env)
		} else if err == nil {
			created = true
		}
	}
	if err != nil {
		return nil, false, err
	}
	if env == billing.MerchantEnvironmentLive && m != nil && m.PairedMerchantID == nil {
		// Only a call that created the live book passes its ownerUserID to the
		// paired test book; an existing merchant's test book mirrors the live
		// book's actual AuthKit members instead of adopting a new caller.
		pairOwner := ""
		if created {
			pairOwner = ownerUserID
		}
		paired, _, pairErr := ensurePairedTestBook(ctx, store, m, pairOwner)
		if pairErr != nil {
			return nil, false, pairErr
		}
		m = paired
	}
	return m, created, nil
}

func ensurePairedTestBook(ctx context.Context, store provisionStore, live *merchants.Merchant, ownerUserID string) (*merchants.Merchant, bool, error) {
	if live == nil || live.Environment != billing.MerchantEnvironmentLive || live.Status != merchants.StatusActive || live.PermissionGroupID == "" {
		return live, false, nil
	}
	if live.PairedMerchantID != nil {
		return live, false, nil
	}
	twin, err := store.GetBySlugAndEnvironment(ctx, live.Slug, billing.MerchantEnvironmentTest)
	switch {
	case err == nil && twin != nil:
		if twin.PairedMerchantID != nil && *twin.PairedMerchantID != live.ID {
			return live, false, fmt.Errorf("%w: test book %s for %q is already paired to %s", billing.ErrConflict, twin.ID, live.Slug, twin.PairedMerchantID)
		}
		if err := store.Pair(ctx, live.ID, twin.ID); err != nil {
			return nil, false, err
		}
		refreshed, err := store.Get(ctx, live.ID)
		if err != nil {
			return nil, false, err
		}
		return refreshed, false, nil
	case !errors.Is(err, billing.ErrMerchantNotFound):
		return nil, false, err
	}

	testOwner := strings.TrimSpace(ownerUserID)
	var extraMembers []iam.GroupMember
	if testOwner == "" {
		members, err := store.LiveGroupUserMembers(ctx, live.PermissionGroupID)
		if err != nil {
			return nil, false, err
		}
		for _, member := range members {
			if member.Role == MerchantOwner && testOwner == "" {
				testOwner = member.Subject.ID
				continue
			}
			if !isCustomRole(member.Role.Name()) {
				extraMembers = append(extraMembers, member)
			}
		}
	}

	testBook, err := store.Create(ctx, live.Slug, billing.MerchantEnvironmentTest, testOwner, extraMembers)
	if errors.Is(err, billing.ErrMerchantNameTaken) {
		twin, getErr := store.GetBySlugAndEnvironment(ctx, live.Slug, billing.MerchantEnvironmentTest)
		if getErr != nil {
			return nil, false, getErr
		}
		if twin.PairedMerchantID == nil {
			if pairErr := store.Pair(ctx, live.ID, twin.ID); pairErr != nil {
				return nil, false, pairErr
			}
		} else if *twin.PairedMerchantID != live.ID {
			return nil, false, fmt.Errorf("%w: test book %s for %q is already paired to %s", billing.ErrConflict, twin.ID, live.Slug, twin.PairedMerchantID)
		}
		refreshed, getErr := store.Get(ctx, live.ID)
		if getErr != nil {
			return nil, false, getErr
		}
		return refreshed, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if testBook.PairedMerchantID == nil || *testBook.PairedMerchantID != live.ID {
		if err := store.Pair(ctx, live.ID, testBook.ID); err != nil {
			return nil, false, err
		}
	}
	refreshed, err := store.Get(ctx, live.ID)
	if err != nil {
		return nil, false, err
	}
	return refreshed, true, nil
}

func reconcilePairedTestBooks(ctx context.Context, store provisionStore, logger *slog.Logger) (int, error) {
	candidates, err := store.ListUnpairedLiveMerchantIDs(ctx)
	if err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	release, err := store.LockBackfill(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	paired := 0
	for _, id := range candidates {
		m, err := store.Get(ctx, id)
		if errors.Is(err, billing.ErrMerchantNotFound) {
			continue
		}
		if err != nil {
			return paired, err
		}
		if m.Status != merchants.StatusActive || m.Environment != billing.MerchantEnvironmentLive || m.PermissionGroupID == "" || m.PairedMerchantID != nil {
			continue
		}
		refreshed, created, err := ensurePairedTestBook(ctx, store, m, "")
		if errors.Is(err, billing.ErrConflict) {
			if logger != nil {
				logger.WarnContext(ctx, "controlplane: skipped pairing live merchant due to conflicting test book", "merchant_id", m.ID.String(), "slug", m.Slug, logx.Err(err))
			}
			continue
		}
		if err != nil {
			return paired, fmt.Errorf("controlplane: backfill paired test book for %q (%s): %w", m.Slug, m.ID, err)
		}
		if refreshed != nil && refreshed.PairedMerchantID != nil {
			paired++
			if created {
				if err := store.CopyDisplayName(ctx, refreshed.ID, *refreshed.PairedMerchantID); err != nil && logger != nil {
					logger.WarnContext(ctx, "controlplane: copy display name to backfilled test book failed", "merchant_id", refreshed.ID.String(), "test_merchant_id", refreshed.PairedMerchantID.String(), logx.Err(err))
				}
			}
		}
	}
	if paired > 0 && logger != nil {
		logger.InfoContext(ctx, "controlplane: backfilled paired test books", "paired", paired)
	}
	return paired, nil
}
