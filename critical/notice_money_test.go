//go:build integration

package critical_test

import (
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/internal/notice"
)

// noticeMoney makes alpha's PSPs live, as a live merchant's are, while a
// customer notice job runs: a world with test seams has test PSPs only, and
// a notice of a fact on a test PSP is told nowhere. The rows return to their
// declared environments once no notice job runs. A provider webhook, which
// reaches its PSP by its money class, waits for the notice jobs and runs with
// the PSPs as declared (world.asDeclared).
type noticeMoney struct {
	river.MiddlewareDefaults
	w *world

	gate     sync.RWMutex
	mu       sync.Mutex
	running  int
	declared map[uuid.UUID]string
}

// liveNotices gives the world's fleets a noticeMoney.
func liveNotices(w *world) {
	if w.money != nil {
		return
	}
	w.money = &noticeMoney{w: w}
	w.river = append(w.river, func(c *river.Config) { c.Middleware = append(c.Middleware, w.money) })
}

func (m *noticeMoney) Work(ctx context.Context, job *rivertype.JobRow, doInner func(context.Context) error) error {
	if job.Kind != notice.JobKind {
		return doInner(ctx)
	}
	m.gate.RLock()
	defer m.gate.RUnlock()
	if err := m.enter(); err != nil {
		return err
	}
	defer m.exit()
	return doInner(ctx)
}

func (m *noticeMoney) enter() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running++; m.running > 1 {
		return nil
	}
	rows, err := m.w.pool.Query(context.Background(), "WITH declared AS (SELECT id, environment FROM "+m.table()+
		" WHERE merchant_id = $1 AND rail <> 'solana' AND environment <> 'live' FOR UPDATE)"+
		" UPDATE "+m.table()+" p SET environment = 'live' FROM declared d WHERE p.id = d.id RETURNING d.id, d.environment", m.w.alpha.MerchantID().UUID())
	if err != nil {
		m.running--
		return err
	}
	m.declared = map[uuid.UUID]string{}
	for rows.Next() {
		var id uuid.UUID
		var environment string
		if err := rows.Scan(&id, &environment); err != nil {
			rows.Close()
			m.running--
			return err
		}
		m.declared[id] = environment
	}
	rows.Close()
	return rows.Err()
}

func (m *noticeMoney) exit() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running--; m.running > 0 {
		return
	}
	for id, environment := range m.declared {
		_, _ = m.w.pool.Exec(context.Background(), "UPDATE "+m.table()+" SET environment = $2 WHERE id = $1", id, environment)
	}
	m.declared = nil
}

func (m *noticeMoney) table() string { return pgx.Identifier{m.w.schema, "psps"}.Sanitize() }

// asDeclared runs call, a provider webhook, with the world's PSPs as
// declared: no customer notice job runs meanwhile.
func (w *world) asDeclared(call func()) {
	if w.money != nil {
		w.money.gate.Lock()
		defer w.money.gate.Unlock()
	}
	call()
}
