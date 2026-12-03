package solana

import (
	"context"
	"fmt"
	"strings"
	"time"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/internal/db"
	solanarpc "github.com/open-rails/openrails/internal/integrations/solana"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// SolanaPayService puts a transaction request's reference under the poller's
// watch.
type SolanaPayService struct {
	db    *db.DB
	clock clockwork.Clock
}

// MintInfoSource reads a mint's current token program, fee and hook.
type MintInfoSource interface {
	MintInfo(ctx context.Context, mint solanago.PublicKey) (*solanarpc.MintInfo, error)
}

// NewSolanaPayService creates a new SolanaPayService.
func NewSolanaPayService(db *db.DB, clocks ...clockwork.Clock) *SolanaPayService {
	return &SolanaPayService{db: db, clock: timeutil.FirstClock(clocks...)}
}

func (s *SolanaPayService) now() time.Time {
	if s.clock != nil {
		return s.clock.Now()
	}
	return time.Now() //openrails:clock default when no clock is supplied
}

// RequireMintInfo reads a mint's current program, fee and hook through an
// armed reader.
func RequireMintInfo(ctx context.Context, chain MintInfoSource, mint string) (*solanarpc.MintInfo, error) {
	if chain == nil {
		return nil, fmt.Errorf("solana: no mint reader armed (mint %s)", mint)
	}
	key, err := solanago.PublicKeyFromBase58(strings.TrimSpace(mint))
	if err != nil {
		return nil, fmt.Errorf("solana: invalid mint %q: %w", mint, err)
	}
	return chain.MintInfo(ctx, key)
}

// WatchReference puts a transaction-request collection's reference under the
// poller's watch from its credit deadline. Idempotent per collection.
func (s *SolanaPayService) WatchReference(ctx context.Context, kind ReferenceKind, collectionID uuid.UUID, reference string, deadline time.Time) error {
	return StartWatch(ctx, s.db, kind, collectionID, strings.TrimSpace(reference), deadline, s.now())
}
