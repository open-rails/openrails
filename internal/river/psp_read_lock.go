package riverjobs

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
)

const (
	// pspReadLockContentionSnooze is how long a PSP reads or catch-up job
	// snoozes when another live session holds the PSP's advisory lock. Kept at
	// 1s so readiness checks distinguish a contended run from an idle/sleeping
	// one and tight test budgets are not burned by multi-second waits.
	pspReadLockContentionSnooze = time.Second

	// pspReadLockErrorSnooze is how long a PSP reads or catch-up job snoozes
	// when dialing or probing the advisory lock session fails transiently.
	pspReadLockErrorSnooze = 5 * time.Second

	// pspReadLockAcquireTimeout bounds dialing the lock session and probing
	// pg_try_advisory_lock.
	pspReadLockAcquireTimeout = 10 * time.Second

	// pspReadLockReleaseTimeout bounds unlocking and closing the lock session.
	pspReadLockReleaseTimeout = 5 * time.Second
)

var (
	// pspReadLockKeepaliveInterval is how often a held lock session runs
	// SELECT 1 so idle_session_timeout or NAT drops do not silently sever the
	// session, and so server-side session loss fences the worker promptly.
	// Overridden in tests.
	pspReadLockKeepaliveInterval = 10 * time.Second

	// pspReadLockKeepaliveTimeout bounds each keepalive SELECT 1 probe.
	pspReadLockKeepaliveTimeout = 5 * time.Second

	// errPSPReadLockLost is the cancel cause on workCtx when the dedicated
	// Postgres session holding the PSP read advisory lock drops mid-run.
	errPSPReadLockLost = errors.New("psp read lock session lost")
)

const (
	pspReadLockNamespace           = "openrails:psp_read\x00"
	pspHistoryLockNamespace        = "openrails:psp_history\x00"
	pspTransactionsLockNamespace   = "openrails:psp_transactions\x00"
	pspVaultHydrationLockNamespace = "openrails:psp_vault_hydration\x00"
	pspResidualSweepLockNamespace  = "openrails:psp_residual_sweep\x00"
)

// pspLockKey derives a deterministic 64-bit Postgres advisory lock key for one
// (namespace, schema, merchant, PSP) tuple so isolated schemas and independent
// worker families (reads/catch-up vs history) never collide.
func pspLockKey(namespace, schema string, mid, pspID uuid.UUID) int64 {
	h := sha256.New()
	_, _ = h.Write([]byte(namespace))
	_, _ = h.Write([]byte(schema))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(mid[:])
	_, _ = h.Write(pspID[:])
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return int64(binary.BigEndian.Uint64(sum[:8])) // #nosec G115 -- 64-bit hash reinterpreted as signed bigint advisory lock key
}

// pspReadLockKey derives a deterministic 64-bit Postgres advisory lock key for
// one (schema, merchant, PSP) tuple so isolated schemas never collide.
func pspReadLockKey(schema string, mid, pspID uuid.UUID) int64 {
	return pspLockKey(pspReadLockNamespace, schema, mid, pspID)
}

// pspHistoryLockKey derives a deterministic 64-bit Postgres advisory lock key
// for one (schema, merchant, PSP) history worker tuple so two
// openrails.psp_history / openrails.ccbill_history jobs never run concurrently
// on the same PSP without blocking openrails.psp_reads or openrails.psp_catch_up.
func pspHistoryLockKey(schema string, mid, pspID uuid.UUID) int64 {
	return pspLockKey(pspHistoryLockNamespace, schema, mid, pspID)
}

func pspTransactionsLockKey(schema string, mid, pspID uuid.UUID) int64 {
	return pspLockKey(pspTransactionsLockNamespace, schema, mid, pspID)
}

func pspVaultHydrationLockKey(schema string, mid, pspID uuid.UUID) int64 {
	return pspLockKey(pspVaultHydrationLockNamespace, schema, mid, pspID)
}

func pspResidualSweepLockKey(schema string, mid, pspID uuid.UUID) int64 {
	return pspLockKey(pspResidualSweepLockNamespace, schema, mid, pspID)
}

// acquirePSPReadLock acquires a non-blocking, Postgres session-scoped advisory
// lock for (schema, mid, pspID) on a dedicated session dialed via
// database.ConnectSession.
//
// Dialing a dedicated session keeps the lock safe behind PgBouncer in
// transaction mode, avoids pinning a slot from the query pool during provider
// network I/O, and ensures a process crash or broken session releases the lock
// immediately without ever returning a lock-holding connection to a pool.
//
// While the lock is held, a background keepalive runs SELECT 1 on the session;
// if the session drops (e.g., idle_session_timeout, NAT drop, or backend
// termination), workCtx is canceled immediately with errPSPReadLockLost so the
// worker fences itself rather than running concurrently with another worker.
func acquirePSPReadLock(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error) {
	workCtx, _, release, acquired, err = acquirePSPReadLockConn(ctx, database, mid, pspID)
	return workCtx, release, acquired, err
}

func acquirePSPReadLockConn(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, conn *pgx.Conn, release func(), acquired bool, err error) {
	return acquirePSPLockConn(ctx, database, pspReadLockNamespace, mid, pspID)
}

// acquirePSPHistoryLock acquires a non-blocking, Postgres session-scoped
// advisory lock for (schema, mid, pspID) under pspHistoryLockNamespace so two
// openrails.psp_history workers never run concurrently on the same PSP.
func acquirePSPHistoryLock(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error) {
	workCtx, _, release, acquired, err = acquirePSPHistoryLockConn(ctx, database, mid, pspID)
	return workCtx, release, acquired, err
}

func acquirePSPHistoryLockConn(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, conn *pgx.Conn, release func(), acquired bool, err error) {
	return acquirePSPLockConn(ctx, database, pspHistoryLockNamespace, mid, pspID)
}

// acquirePSPTransactionsLock acquires a non-blocking, Postgres session-scoped
// advisory lock for (schema, mid, pspID) under pspTransactionsLockNamespace so
// two openrails.psp_transactions workers never run concurrently on the same PSP.
func acquirePSPTransactionsLock(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error) {
	workCtx, _, release, acquired, err = acquirePSPLockConn(ctx, database, pspTransactionsLockNamespace, mid, pspID)
	return workCtx, release, acquired, err
}

// acquirePSPVaultHydrationLock acquires a non-blocking, Postgres session-scoped
// advisory lock for (schema, mid, pspID) under pspVaultHydrationLockNamespace so
// two openrails.psp_vault_hydration workers never run concurrently on the same PSP.
func acquirePSPVaultHydrationLock(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error) {
	workCtx, _, release, acquired, err = acquirePSPLockConn(ctx, database, pspVaultHydrationLockNamespace, mid, pspID)
	return workCtx, release, acquired, err
}

// acquirePSPResidualSweepLock acquires a non-blocking, Postgres session-scoped
// advisory lock for (schema, mid, pspID) under pspResidualSweepLockNamespace so
// two openrails.psp_residual_sweep workers never run concurrently on the same PSP.
func acquirePSPResidualSweepLock(ctx context.Context, database *db.DB, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, release func(), acquired bool, err error) {
	workCtx, _, release, acquired, err = acquirePSPLockConn(ctx, database, pspResidualSweepLockNamespace, mid, pspID)
	return workCtx, release, acquired, err
}

func acquirePSPLockConn(ctx context.Context, database *db.DB, namespace string, mid billing.MerchantID, pspID uuid.UUID) (workCtx context.Context, conn *pgx.Conn, release func(), acquired bool, err error) {
	if database == nil || database.Pool() == nil {
		return nil, nil, nil, false, errors.New("psp read lock: database pool not wired")
	}
	acquireCtx, cancel := context.WithTimeout(ctx, pspReadLockAcquireTimeout)
	defer cancel()

	conn, err = database.ConnectSession(acquireCtx)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("psp read lock: connect session: %w", err)
	}

	key := pspLockKey(namespace, database.DataPool().Schema(), mid.UUID(), pspID)
	var ok bool
	err = conn.QueryRow(acquireCtx, "SELECT pg_try_advisory_lock($1::bigint)", key).Scan(&ok) //openrails:session conn is a dedicated session dialed for the PSP read lock
	if err != nil {
		closePSPReadLockConn(conn, key, false)
		return nil, nil, nil, false, fmt.Errorf("psp read lock: try lock: %w", err)
	}
	if !ok {
		closePSPReadLockConn(conn, key, false)
		return nil, nil, nil, false, nil
	}

	workCtx, cancelWork := context.WithCancelCause(ctx)
	pingCtx, cancelPing := context.WithCancel(context.Background())
	stopKeepalive := make(chan struct{})
	keepaliveDone := make(chan struct{})
	interval := pspReadLockKeepaliveInterval
	pingTimeout := pspReadLockKeepaliveTimeout

	go func() {
		defer close(keepaliveDone)
		if interval <= 0 {
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopKeepalive:
				return
			case <-workCtx.Done():
				return
			case <-ticker.C:
				probeCtx, probeCancel := context.WithTimeout(pingCtx, pingTimeout)
				var one int
				pingErr := conn.QueryRow(probeCtx, "SELECT 1").Scan(&one)
				probeCancel()
				if pingErr != nil {
					select {
					case <-stopKeepalive:
					default:
						cancelWork(fmt.Errorf("%w: %w", errPSPReadLockLost, pingErr))
					}
					return
				}
			}
		}
	}()

	var once sync.Once
	release = func() {
		once.Do(func() {
			close(stopKeepalive)
			cancelPing()
			<-keepaliveDone
			cancelWork(nil)
			closePSPReadLockConn(conn, key, true)
		})
	}
	return workCtx, conn, release, true, nil
}

func closePSPReadLockConn(conn *pgx.Conn, key int64, unlock bool) {
	unlockCtx, cancel := context.WithTimeout(context.Background(), pspReadLockReleaseTimeout)
	defer cancel()
	if unlock {
		// Synchronous unlock guarantees the lock is released on Postgres before
		// release() returns; the dedicated session is closed unconditionally
		// afterwards even if unlock fails or the connection is broken.
		_, _ = conn.Exec(unlockCtx, "SELECT pg_advisory_unlock($1::bigint)", key) //openrails:session conn is a dedicated session dialed for the PSP read lock
	}
	closeCtx := unlockCtx
	if closeCtx.Err() != nil {
		var closeCancel context.CancelFunc
		closeCtx, closeCancel = context.WithTimeout(context.Background(), time.Second)
		defer closeCancel()
	}
	_ = conn.Close(closeCtx)
}
