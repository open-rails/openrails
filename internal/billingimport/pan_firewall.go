package billingimport

import (
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrInvalidDeclaredInput identifies a refused host-authored field before any
// database work. HTTP callers receive the same invalid_param contract.
var ErrInvalidDeclaredInput = apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, "import billing: invalid declared input")

// A declared book is host-authored free text that lands in the same columns
// purchase writes and the merchant archive later exports: rail_method_ref,
// initial_transaction_id, last_four, card_type, expiry_date, source_id and
// a customer's contact email and name. Purchase scans those names and the archive scans those
// columns, so this door — the only other way into them — scans them too. A
// card number in a declared book would be stored under SAQ A exactly as one
// pasted into purchase would.
//
// Fail closed on the whole book: a declared import is one transaction, and a
// PAN in any row means the host's export is leaking cards, not that one row is
// bad.
func rejectDeclaredPANs(book DeclaredBilling) error {
	refuse := func(where, value string) error {
		if !cardguard.ContainsPAN(value) {
			return nil
		}
		return fmt.Errorf("%w: %s contains a card-number-shaped value: raw PANs must never reach OpenRails (SAQ A) — declare the provider's vault handle, never the card", ErrInvalidDeclaredInput, where)
	}
	scan := func(where string, values ...string) error {
		for _, value := range values {
			if err := refuse(where, value); err != nil {
				return err
			}
		}
		return nil
	}

	if err := scan("default_psp.key", book.DefaultPSP.Key); err != nil {
		return err
	}
	for i, c := range book.Customers {
		if c.Contact != nil {
			// A username is an identifier, often a long numeric platform id,
			// and is not scanned.
			if err := scan(fmt.Sprintf("customers[%d].contact.email", i), c.Contact.Email); err != nil {
				return err
			}
			if err := scan(fmt.Sprintf("customers[%d].contact.name", i), c.Contact.Name); err != nil {
				return err
			}
		}
	}
	for i, method := range book.PaymentMethods {
		if err := scan(fmt.Sprintf("payment_methods[%d]", i), method.SourceID, string(method.Rail), method.PSP.Key, method.RailCustomerRef, method.RailMethodRef); err != nil {
			return err
		}
	}
	for i, c := range book.PSPCustomers {
		if err := scan(fmt.Sprintf("psp_customers[%d]", i), c.SourceID, string(c.Rail), c.PSP.Key, c.RemoteCustomerRef); err != nil {
			return err
		}
	}
	for i, sub := range book.Subscriptions {
		where := fmt.Sprintf("subscriptions[%d]", i)
		if err := scan(where, sub.SourceID, string(sub.Rail), sub.RailSubscriptionID, sub.RailTransactionID, sub.PSP.Key); err != nil {
			return err
		}
		if sub.End != nil {
			if err := scan(where+".end", string(sub.End.CancelType)); err != nil {
				return err
			}
		}
	}
	for i, grant := range book.AdminGrants {
		if err := scan(fmt.Sprintf("admin_grants[%d]", i), grant.SourceID); err != nil {
			return err
		}
	}
	for i, p := range book.Purchases {
		if err := scan(fmt.Sprintf("purchases[%d]", i), p.SourceID, string(p.Rail), p.PSP.Key, p.TransactionID); err != nil {
			return err
		}
	}
	return nil
}
