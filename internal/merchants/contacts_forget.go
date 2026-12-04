package merchants

import (
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
)

// KindContactsForget is ContactsForgetArgs' River kind.
const KindContactsForget = "openrails.notifier_contacts_forget"

// ContactsForgetDelay is how long after a recorded change of a merchant's
// notifications its kept contacts are forgotten: by then every replica
// serves the change, a rolling deploy's included.
const ContactsForgetDelay = time.Hour

// ContactsForgetArgs forgets the contacts the built-in notifier keeps of a
// merchant's customers a publishing destination tells, as the configuration
// it then serves says. The history entry of a change of the merchant's
// notifications queues it, ContactsForgetDelay later, in its own
// transaction: once per change, never on a replica's own view.
type ContactsForgetArgs struct {
	MerchantID uuid.UUID `json:"merchant_id"`
}

func (ContactsForgetArgs) Kind() string { return KindContactsForget }

func (ContactsForgetArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: "billing", MaxAttempts: 25}
}
