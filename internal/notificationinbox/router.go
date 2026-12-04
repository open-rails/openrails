package notificationinbox

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/notice"
)

// ErrHeld is a publication a destination that keeps its notices' state
// holds while the merchant's writes are readonly (notice.Delivery.ReadOnly).
var ErrHeld = errors.New("customer notice held")

// EndpointError is one of a merchant's destinations failing to take a
// notice: Endpoint and Digest name it (config.NotificationChannel), Broken
// when only a person's fix changes it (ErrBroken), Waiting when it was not
// called because an open notices.endpoint item records it broken at this
// configuration.
type EndpointError struct {
	Endpoint, Digest string
	Broken, Waiting  bool
	Err              error
}

func (e *EndpointError) Error() string {
	return fmt.Sprintf("notice destination %s: %v", e.Endpoint, e.Err)
}

func (e *EndpointError) Unwrap() error { return e.Err }

// errWaiting is why a waiting destination was not called.
var errWaiting = errors.New("it waits for its fix")

// Publisher is merchant's one notify.Publisher. Each change goes to the
// destination its recipient's issuer picks (Channel): a document endpoint
// or the host's channel, else direct, which takes every customer no other
// does. A destination that keeps its notices' state holds a publication
// while the merchant's writes are readonly (ErrHeld), and one recorded
// broken is not called; its failures are EndpointError, a delivery clears
// its notices.endpoint item. The issuer is the job's (notice.Delivery), else
// the customer's row.
func (c *Channels) Publisher(d *db.DB, merchant billing.MerchantID, direct notify.Publisher) notify.Publisher {
	return router{channels: c, db: d, merchant: merchant, direct: direct}
}

type router struct {
	channels *Channels
	db       *db.DB
	merchant billing.MerchantID
	direct   notify.Publisher
}

func (r router) Publish(ctx context.Context, batch []notify.Publication, tx ...pgx.Tx) error {
	for _, p := range batch {
		err := r.to(ctx, p.RecipientID, true, func(ctx context.Context, to notify.Publisher) error {
			return to.Publish(ctx, []notify.Publication{p}, tx...)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r router) Withdraw(ctx context.Context, batch []notify.Withdrawal, tx ...pgx.Tx) error {
	for _, w := range batch {
		err := r.to(ctx, w.RecipientID, false, func(ctx context.Context, to notify.Publisher) error {
			return to.Withdraw(ctx, []notify.Withdrawal{w}, tx...)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r router) to(ctx context.Context, recipient string, publication bool, call func(context.Context, notify.Publisher) error) error {
	d, known := notice.DeliveryOf(ctx)
	issuer := d.Issuer
	if !known {
		var err error
		if issuer, err = r.issuer(ctx, recipient); err != nil {
			return err
		}
	}
	ch, err := r.channels.Channel(ctx, r.merchant, issuer)
	switch {
	case errors.Is(err, ErrBroken):
		return &EndpointError{Endpoint: ch.Endpoint, Digest: ch.Digest, Broken: true, Err: err}
	case err != nil:
		return err
	case ch == nil || ch.Publisher == nil:
		if r.direct == nil {
			return nil
		}
		return call(ctx, r.direct)
	case publication && d.ReadOnly:
		return ErrHeld
	}
	waits, err := incidents.NoticeEndpointWaits(ctx, r.db.Gen(ctx), r.merchant.UUID(), ch.Endpoint, ch.Digest)
	if err != nil {
		return err
	}
	if waits {
		return &EndpointError{Endpoint: ch.Endpoint, Digest: ch.Digest, Broken: true, Waiting: true, Err: errWaiting}
	}
	if err := call(ctx, ch.Publisher); err != nil {
		return &EndpointError{Endpoint: ch.Endpoint, Digest: ch.Digest, Broken: errors.Is(err, ErrBroken), Err: err}
	}
	return incidents.ClearOn(ctx, r.db, incidents.NoticesEndpoint, "", ch.Endpoint)
}

// issuer is the recipient customer's issuer; "" for the host's own users or
// a customer without a row.
func (r router) issuer(ctx context.Context, recipient string) (string, error) {
	id, err := uuid.Parse(recipient)
	if err != nil {
		return "", fmt.Errorf("%w: recipient %q", notify.ErrInvalid, recipient)
	}
	row, err := r.db.Gen(ctx).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: r.merchant.UUID(), ID: id})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.Issuer == nil {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return *row.Issuer, nil
}
