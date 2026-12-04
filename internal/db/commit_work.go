package db

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// Stage orders the work a transaction keeps until it commits. Each stage
// locks its rows at commit, after every statement-time lock, lowest stage
// first, so two committing transactions never wait on each other in opposite
// orders.
type Stage int

const (
	// StageBalanceActions evaluates the balances the transaction changed.
	StageBalanceActions Stage = iota + 1
	// StageEventLog numbers the transaction's events into their streams.
	// Work queued for any stage once it has run is refused.
	StageEventLog
)

// CommitStage is one stage's work in one transaction or savepoint.
type CommitStage interface {
	// Pending reports work Settle has yet to write.
	Pending() bool
	// Settle writes the work in tx at commit, leaving none pending.
	Settle(ctx context.Context, tx pgx.Tx) error
	// Merge takes the work of a released savepoint, of the same stage and
	// type.
	Merge(released CommitStage)
}

// ErrWorkAfterFlush is commit work queued once the event log has flushed:
// it would lock out of order.
var ErrWorkAfterFlush = errors.New("db: commit work queued after the event log flushed")

// commitWork is a transaction's work by stage. A savepoint has its own,
// moved into its parent's when it is released and dropped when it is rolled
// back.
type commitWork struct {
	parent  *commitWork
	stages  map[Stage]CommitStage
	flushed bool
	// after runs once the transaction has committed; undo once it, or this
	// savepoint, has rolled back.
	after []func(context.Context)
	undo  []func(context.Context)
}

func newCommitWork(parent *commitWork) *commitWork {
	return &commitWork{parent: parent, stages: map[Stage]CommitStage{}}
}

// CommitWork is stage s's work in the transaction q runs in, made by fresh on
// first use. ok is false where OpenRails does not commit that transaction (a
// host's) or q holds none: the caller writes its work inline. The value
// belongs to the current transaction or savepoint; fetch it on each write
// rather than keeping it.
func CommitWork[W CommitStage](q *gen.Queries, s Stage, fresh func() W) (W, bool) {
	var zero W
	if q == nil {
		return zero, false
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.work == nil {
		return zero, false
	}
	if w, ok := tx.work.stages[s]; ok {
		return w.(W), true
	}
	w := fresh()
	tx.work.stages[s] = w
	return w, true
}

// settle runs a transaction's stages, lowest first, until none has work. A
// savepoint's work waits for its release.
func (w *commitWork) settle(ctx context.Context, tx pgx.Tx) error {
	if w == nil || w.parent != nil {
		return nil
	}
	for {
		s, stage := w.lowest()
		if stage == nil {
			return nil
		}
		if w.flushed {
			return fmt.Errorf("%w (stage %d)", ErrWorkAfterFlush, s)
		}
		if err := stage.Settle(ctx, tx); err != nil {
			return err
		}
		if stage.Pending() {
			return fmt.Errorf("db: commit stage %d settled with work left", s)
		}
		w.flushed = w.flushed || s == StageEventLog
	}
}

// lowest is the lowest stage with work.
func (w *commitWork) lowest() (Stage, CommitStage) {
	keys := make([]Stage, 0, len(w.stages))
	for s, stage := range w.stages {
		if stage.Pending() {
			keys = append(keys, s)
		}
	}
	if len(keys) == 0 {
		return 0, nil
	}
	s := slices.Min(keys)
	return s, w.stages[s]
}

// AfterCommit runs fn once the transaction q runs in has committed, outside
// it; a rollback, or a rolled-back savepoint's, drops it. false where this
// package does not commit that transaction (a host's) or q holds none: the
// caller does its work some other way.
func AfterCommit(q *gen.Queries, fn func(ctx context.Context)) bool {
	if q == nil {
		return false
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.work == nil {
		return false
	}
	tx.work.after = append(tx.work.after, fn)
	return true
}

// AfterRollback runs fn if the transaction q runs in, or its current
// savepoint, rolls back: it undoes work done outside the database. false
// where this package does not commit that transaction (a host's) or q holds
// none.
func AfterRollback(q *gen.Queries, fn func(ctx context.Context)) bool {
	if q == nil {
		return false
	}
	tx, ok := q.DBTX().(schemaTx)
	if !ok || tx.work == nil {
		return false
	}
	tx.work.undo = append(tx.work.undo, fn)
	return true
}

// committed runs a committed transaction's after-commit work; a savepoint's
// moved to its parent on release.
func (w *commitWork) committed(ctx context.Context) {
	if w == nil || w.parent != nil {
		return
	}
	w.undo = nil
	after := w.after
	w.after = nil
	for _, fn := range after {
		fn(ctx)
	}
}

// release moves a released savepoint's work into its parent's.
func (w *commitWork) release() {
	if w == nil || w.parent == nil {
		return
	}
	w.parent.after, w.after = append(w.parent.after, w.after...), nil
	w.parent.undo, w.undo = append(w.parent.undo, w.undo...), nil
	for s, stage := range w.stages {
		if !stage.Pending() {
			continue
		}
		if mine, ok := w.parent.stages[s]; ok {
			mine.Merge(stage)
		} else {
			w.parent.stages[s] = stage
		}
	}
	clear(w.stages)
}

// discard drops the work of a transaction or savepoint rolled back, and
// runs its undo work.
func (w *commitWork) discard(ctx context.Context) {
	if w == nil {
		return
	}
	clear(w.stages)
	w.after = nil
	undo := w.undo
	w.undo = nil
	for _, fn := range undo {
		fn(ctx)
	}
}

// settleCommitWork settles tx's work when tx is a transaction this package
// began; a savepoint's waits for its release.
func settleCommitWork(ctx context.Context, tx pgx.Tx) error {
	if scoped, ok := tx.(schemaTx); ok {
		return scoped.work.settle(ctx, tx)
	}
	return nil
}
