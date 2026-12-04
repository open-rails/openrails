package riverjobs

import (
	"context"
	"fmt"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/identity"
	"github.com/open-rails/openrails/internal/merchants"
)

// NoticeDestinations are the merchants' notice destinations as this process
// serves them (notificationinbox.Channels).
type NoticeDestinations interface {
	// Publishes: merchant's customers of issuer have a publishing destination.
	Publishes(ctx context.Context, merchant billing.MerchantID, issuer string) (bool, error)
	// PublishesAny: some customer of merchant has one.
	PublishesAny(ctx context.Context, merchant billing.MerchantID) (bool, error)
}

// ContactsForgetWorker forgets the contacts the built-in notifier keeps of a
// merchant's customers whose notices a publishing destination now takes,
// ContactsForgetDelay after the change of its notifications was recorded. It
// reads the merchant's configuration fresh first, and decides by what this
// process then serves: a contact written before that read is forgotten with
// the rest. An erasure's mark stays.
type ContactsForgetWorker struct {
	WorkerDefaults[merchants.ContactsForgetArgs]
	DB           *db.DB
	Destinations NoticeDestinations
	// Reload reads the merchant's configuration fresh.
	Reload func(context.Context, billing.MerchantID) error
}

func (w *ContactsForgetWorker) Work(ctx context.Context, job *river.Job[merchants.ContactsForgetArgs]) error {
	mid := billing.MerchantID(job.Args.MerchantID)
	if w.Reload != nil {
		if err := w.Reload(ctx, mid); err != nil {
			return fmt.Errorf("contacts forget: reload: %w", err)
		}
	}
	return w.DB.RunInMerchantScope(ctx, mid, "contacts forget", func(ctx context.Context) error {
		publishes, err := w.Destinations.PublishesAny(ctx, mid)
		if err != nil || !publishes {
			return err
		}
		_, err = identity.Kept{DB: w.DB}.Forget(ctx, mid, func(issuer string) (bool, error) { return w.Destinations.Publishes(ctx, mid, issuer) })
		return err
	})
}
