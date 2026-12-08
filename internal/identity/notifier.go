package identity

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/helpers/message"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// Notifier is where the built-in notifier reaches a merchant's customers:
// the host's directory (Deps.Contacts), asked for each customer by its
// issuer, and for the customers it does not hold the notifier's own
// contacts (Kept). Host-supplied directory emails (Deps.Contacts,
// Deps.UserInfo, and AuthKit SCIM) are trusted as given; token claims stored
// in Kept require email_verified. A customer the host holds is read from it
// alone.
type Notifier struct {
	// Host is the host's directory; nil reads only Kept.
	Host message.Contacts
	Kept Kept
}

// Recipients are the merchant's customers among ids where a message reaches
// them, keyed by id; one neither source holds is absent.
func (n Notifier) Recipients(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]message.Recipient, error) {
	out := make(map[uuid.UUID]message.Recipient, len(ids))
	for start := 0; start < len(ids); start += liveBatch {
		chunk := ids[start:min(start+liveBatch, len(ids))]
		if err := n.host(ctx, mid, chunk, out); err != nil {
			return nil, err
		}
		var rest []uuid.UUID
		for _, id := range chunk {
			if _, held := out[id]; !held {
				rest = append(rest, id)
			}
		}
		kept, err := n.Kept.Contacts(ctx, mid, rest)
		if err != nil {
			return nil, err
		}
		for id, c := range kept {
			out[id] = message.Recipient{UserID: id.String(), Name: or(c.Name, c.Username), Email: c.Email}
		}
	}
	return out, nil
}

// host asks the host's directory for ids, each under its issuer; one with no
// customer row yet is asked as the host's own user.
func (n Notifier) host(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID, out map[uuid.UUID]message.Recipient) error {
	if n.Host == nil || len(ids) == 0 {
		return nil
	}
	rows, err := n.Kept.DB.Gen(ctx).ListCustomersByIDs(ctx, gen.ListCustomersByIDsParams{MerchantID: mid.UUID(), Ids: ids})
	if err != nil {
		return err
	}
	issuer := make(map[uuid.UUID]string, len(rows))
	for _, row := range rows {
		issuer[row.ID] = deref(row.Issuer)
	}
	byIssuer := map[string][]string{}
	for _, id := range ids {
		byIssuer[issuer[id]] = append(byIssuer[issuer[id]], id.String())
	}
	for iss, subjects := range byIssuer {
		found, err := n.Host.Recipients(ctx, message.Scope{Tenant: mid.String(), Issuer: iss}, subjects)
		if err != nil {
			return err
		}
		for _, subject := range subjects {
			r, ok := found[subject]
			if !ok {
				continue
			}
			id := uuid.MustParse(subject)
			r.UserID, r.Email, r.Name = subject, strings.TrimSpace(r.Email), strings.TrimSpace(r.Name)
			out[id] = r
		}
	}
	return nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
