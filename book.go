package openrails

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// BookStatus reports whether this database is the billing book's live copy.
// A copy (a restore, a clone) writes nothing to providers until ArmBook.
func (e *Engine) BookStatus(ctx context.Context) (billing.BookStatus, error) {
	if err := e.checkOpen(); err != nil {
		return billing.BookStatus{}, err
	}
	armed, err := controls.BookArmed(ctx, e.engine.App.Runtime.DB.GenDirectory())
	if err != nil {
		return billing.BookStatus{}, fmt.Errorf("read the billing book: %w", err)
	}
	return billing.BookStatus{Armed: armed}, nil
}

// ArmBook records this database as the billing book's one live copy, as
// `openrails book arm` does: each merchant's provider writes then follow its
// controls, and what the copy held runs. Arm a copy only once every other
// copy using the same PSP accounts is stopped for good. params.By is required.
func (e *Engine) ArmBook(ctx context.Context, params billing.ArmBookParams) error {
	if err := e.checkOpen(); err != nil {
		return err
	}
	by := strings.TrimSpace(params.By)
	if by == "" {
		return invalidErr("by is required: who attests that every other copy of the book is stopped")
	}
	rt := e.engine.App.Runtime
	if err := controls.ArmBook(ctx, rt.DB, by, timeutil.FirstClock(rt.Clock).Now()); err != nil {
		return fmt.Errorf("arm the billing book: %w", err)
	}
	return nil
}

func (e *Engine) checkOpen() error {
	if e == nil || e.engine == nil {
		return fmt.Errorf("%w: an initialized Engine is required", billing.ErrUnreachable)
	}
	return e.engine.CheckOpen()
}
