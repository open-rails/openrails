// Package identity is who a merchant's customers are: their contacts, read
// live from the host's directory (Deps.UserInfo; a standalone server's is
// AuthKit's, which issuers push to over SCIM) and, for every customer it does
// not name, from the built-in notifier's contacts (Kept,
// billing.customer_contacts): what the merchant's book declared, and where no
// live directory exists, what the access tokens of the customers it admits
// claimed (Kept.Record).
package identity

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/userinfo"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// Contact is how to reach a customer. SyncedAt describes the kept copy; a
// live directory has none.
type Contact struct {
	CustomerID uuid.UUID
	Email      string
	Name       string
	Username   string
	SyncedAt   *time.Time
}

// Customer is the contact as the API shows it: an empty field is absent.
func (c Contact) Customer() *billing.CustomerContact {
	text := func(v string) *string {
		if v == "" {
			return nil
		}
		return &v
	}
	return &billing.CustomerContact{Email: text(c.Email), Name: text(c.Name), Username: text(c.Username), SyncedAt: c.SyncedAt}
}

// Directory reads the merchant's customers' contacts. A customer it holds no
// contact for is absent, never an error.
type Directory interface {
	Contacts(ctx context.Context, merchantID billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]Contact, error)
	// Search returns at most limit contacts whose email, username or name
	// contains query, ignoring case: people the directory holds, customers
	// of the merchant or not.
	Search(ctx context.Context, merchantID billing.MerchantID, query string, limit int) ([]Contact, error)
	// SearchCustomers is Search kept to the merchant's customers: at most
	// limit eligible customers, those whose username or email is query first,
	// then the newest. A search it cannot answer within its bounds is
	// ErrSearchTooBroad.
	SearchCustomers(ctx context.Context, merchantID billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error)
}

// CustomerFilter selects eligible IDs from a batch. Nil admits the batch.
type CustomerFilter func(context.Context, []uuid.UUID) (map[uuid.UUID]bool, error)

func (filter CustomerFilter) contacts(ctx context.Context, found []Contact) ([]Contact, error) {
	if filter == nil || len(found) == 0 {
		return found, nil
	}
	ids := make([]uuid.UUID, len(found))
	for i, c := range found {
		ids[i] = c.CustomerID
	}
	eligible, err := filter(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(found, func(c Contact) bool { return !eligible[c.CustomerID] }), nil
}

// ErrSearchTooBroad means the search reached its work budget before it could answer.
var ErrSearchTooBroad = errors.New("identity: the search matches too many people to search in full")

// Bounds of one customer search: the merchant's customers it reads itself,
// and the matches of a directory it reads in full. It asks for one more:
// AuthKit answers at most 1,000, so 999 is the most it can show complete.
const (
	customerScan = 5000
	searchWindow = 999
)

// Live asks the host's directory on every read. A customer is its issuer's
// subject (OIDC Core §5.7), so each is asked of its issuer's directory: the
// host's own users of Lookup, and a trusted issuer's of the lookup an
// IssuerLookup gives for it. A standalone server's own accounts are shared
// by its merchants, so they name only a customer who signed in at the
// merchant (sources). A customer no directory answers for is absent.
type Live struct {
	Lookup userinfo.Lookup
	// DB holds each customer's issuer.
	DB *db.DB
	// rows reads the merchant's customers; nil reads DB.
	rows customerRows
}

// customerRow is one of the merchant's customers as a live directory reads it.
type customerRow struct {
	id        uuid.UUID
	issuer    string
	createdAt time.Time
	// signedIn: the customer signed in here with its own credential.
	signedIn   bool
	identified bool
}

// customerRows is a live directory's read of the merchant's own customers.
type customerRows interface {
	countUpTo(ctx context.Context, mid billing.MerchantID, n int) (int, error)
	// newest is a page of customers, newest first, after the row given.
	newest(ctx context.Context, mid billing.MerchantID, after *customerRow, limit int) ([]customerRow, error)
	byIDs(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) ([]customerRow, error)
}

func (l Live) customers() customerRows {
	if l.rows != nil {
		return l.rows
	}
	return dbCustomers{l.DB}
}

type dbCustomers struct{ db *db.DB }

func (d dbCustomers) countUpTo(ctx context.Context, mid billing.MerchantID, n int) (int, error) {
	count, err := d.db.Gen(ctx).CountCustomersUpTo(ctx, gen.CountCustomersUpToParams{MerchantID: mid.UUID(), RowLimit: int32(n)}) // #nosec G115 -- a bound of this package
	return int(count), err
}

func (d dbCustomers) newest(ctx context.Context, mid billing.MerchantID, after *customerRow, limit int) ([]customerRow, error) {
	params := gen.ListCustomersParams{MerchantID: mid.UUID(), RowLimit: int32(limit)} // #nosec G115 -- a bound of this package
	if after != nil {
		params.AfterAt, params.AfterID, params.AfterIdentified = &after.createdAt, &after.id, &after.identified
	}
	rows, err := d.db.Gen(ctx).ListCustomers(ctx, params)
	out := make([]customerRow, 0, len(rows))
	for _, row := range rows {
		c := row.BillingCustomer
		out = append(out, customerRow{id: c.ID, issuer: deref(c.Issuer), createdAt: c.CreatedAt, signedIn: c.SignedInAt != nil, identified: row.Identified})
	}
	return out, err
}

func (d dbCustomers) byIDs(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) ([]customerRow, error) {
	rows, err := d.db.Gen(ctx).ListCustomersByIDs(ctx, gen.ListCustomersByIDsParams{MerchantID: mid.UUID(), Ids: ids})
	return customerRowsOf(rows), err
}

func customerRowsOf(rows []gen.BillingCustomer) []customerRow {
	out := make([]customerRow, 0, len(rows))
	for _, row := range rows {
		out = append(out, customerRow{id: row.ID, issuer: deref(row.Issuer), createdAt: row.CreatedAt, signedIn: row.SignedInAt != nil})
	}
	return out
}

// IssuerLookup is a standalone server's directory: a lookup per merchant and
// issuer, and the server's own accounts, which its merchants share.
type IssuerLookup interface {
	// ForIssuer is merchant mid's users of issuer; "" is those its
	// applications name in assertions (RFC 7523).
	ForIssuer(mid billing.MerchantID, issuer string) userinfo.Lookup
	// Issuers are the issuers merchant mid trusts besides the host.
	Issuers(ctx context.Context, mid billing.MerchantID) ([]string, error)
	// Accounts are the server's own accounts, every merchant's to sign in
	// with: one names a merchant's customer only once that customer signed
	// in there itself.
	Accounts() userinfo.Lookup
}

// source is a lookup and which of the merchant's customers it may name.
type source struct {
	lookup userinfo.Lookup
	names  func(customerRow) bool
}

// sources are what is asked for issuer's customers at mid, in order; the
// first to answer for a customer names it. The host's own directory is its
// merchants' own. A server's accounts are not one merchant's: they name a
// customer who signed in at mid, and its applications' assertions the rest.
func (l Live) sources(mid billing.MerchantID, issuer string) []source {
	of := func(row customerRow) bool { return row.issuer == issuer }
	m, ok := l.Lookup.(IssuerLookup)
	switch {
	case !ok && issuer == "":
		return []source{{l.Lookup, of}}
	case !ok:
		return nil
	case issuer == "":
		signedIn := func(row customerRow) bool { return row.issuer == "" && row.signedIn }
		return []source{{m.Accounts(), signedIn}, {m.ForIssuer(mid, ""), of}}
	}
	return []source{{m.ForIssuer(mid, issuer), of}}
}

// searched are the issuers a search asks: the host's own, then those mid
// trusts.
func (l Live) searched(ctx context.Context, mid billing.MerchantID) ([]string, error) {
	out := []string{""}
	if m, ok := l.Lookup.(IssuerLookup); ok {
		more, err := m.Issuers(ctx, mid)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	return out, nil
}

// rowsOf is mid's customers among ids, by id.
func (l Live) rowsOf(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]customerRow, error) {
	rows, err := l.customers().byIDs(ctx, mid, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]customerRow, len(rows))
	for _, row := range rows {
		out[row.id] = row
	}
	return out, nil
}

// answered is the contacts of a directory's users, and mid's customers
// among them by id.
func (l Live) answered(ctx context.Context, mid billing.MerchantID, users []userinfo.User) ([]Contact, map[uuid.UUID]customerRow, error) {
	var contacts []Contact
	var ids []uuid.UUID
	for _, u := range users {
		if contact, ok := liveContact(u); ok {
			contacts, ids = append(contacts, contact), append(ids, contact.CustomerID)
		}
	}
	rows, err := l.rowsOf(ctx, mid, ids)
	return contacts, rows, err
}

// liveBatch bounds one lookup the host answers.
const liveBatch = 500

func (l Live) Contacts(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]Contact, error) {
	out := make(map[uuid.UUID]Contact, len(ids))
	for start := 0; start < len(ids); start += liveBatch {
		chunk := ids[start:min(start+liveBatch, len(ids))]
		rows, err := l.rowsOf(ctx, mid, chunk)
		if err != nil {
			return nil, err
		}
		members := map[string][]uuid.UUID{}
		for _, id := range chunk {
			if _, ok := rows[id]; !ok {
				// No customer yet: asked as the host's own user.
				rows[id] = customerRow{id: id}
			}
			members[rows[id].issuer] = append(members[rows[id].issuer], id)
		}
		for issuer, group := range members {
			for _, src := range l.sources(mid, issuer) {
				var subjects []string
				for _, id := range group {
					if _, named := out[id]; !named && src.names(rows[id]) {
						subjects = append(subjects, id.String())
					}
				}
				if src.lookup == nil || len(subjects) == 0 {
					continue
				}
				found, err := src.lookup.Get(ctx, subjects)
				if err != nil {
					return nil, err
				}
				for _, u := range found {
					contact, ok := liveContact(u)
					row, asked := rows[contact.CustomerID]
					if _, named := out[contact.CustomerID]; ok && asked && !named && src.names(row) {
						out[contact.CustomerID] = contact
					}
				}
			}
		}
	}
	return out, nil
}

func (l Live) Search(ctx context.Context, mid billing.MerchantID, query string, limit int) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit < 1 {
		return nil, nil
	}
	searched, err := l.searched(ctx, mid)
	if err != nil {
		return nil, err
	}
	out := make([]Contact, 0, limit)
	seen := map[uuid.UUID]bool{}
	for _, issuer := range searched {
		for _, src := range l.sources(mid, issuer) {
			if src.lookup == nil || len(out) >= limit {
				continue
			}
			found, err := src.lookup.Search(ctx, query, limit-len(out))
			if err != nil {
				return nil, err
			}
			contacts, rows, err := l.answered(ctx, mid, found)
			if err != nil {
				return nil, err
			}
			for _, contact := range contacts {
				row, ok := rows[contact.CustomerID]
				if !ok {
					row = customerRow{id: contact.CustomerID}
				}
				if !seen[contact.CustomerID] && src.names(row) {
					seen[contact.CustomerID] = true
					out = append(out, contact)
				}
			}
		}
	}
	return out, nil
}

// SearchCustomers reads the merchant's own customers' contacts when it has
// few enough, and matches them here; else it filters each directory's
// matches to its customers. A directory never knows whose customer a person
// is, so its first limit matches can all be someone else's.
func (l Live) SearchCustomers(ctx context.Context, mid billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit < 1 {
		return nil, nil
	}
	customers, err := l.customers().countUpTo(ctx, mid, customerScan+1)
	if err != nil {
		return nil, err
	}
	if customers <= customerScan {
		return l.scanCustomers(ctx, mid, query, limit, eligible)
	}
	return l.searchDirectories(ctx, mid, query, limit, eligible)
}

// scanCustomers matches every customer's contact, newest first, a page at a
// time.
func (l Live) scanCustomers(ctx context.Context, mid billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error) {
	var found []Contact
	created := map[uuid.UUID]time.Time{}
	var after *customerRow
	for scanned := 0; ; {
		batch := min(liveBatch, customerScan-scanned+1)
		rows, err := l.customers().newest(ctx, mid, after, batch)
		if err != nil {
			return nil, err
		}
		scanned += len(rows)
		if scanned > customerScan {
			return nil, ErrSearchTooBroad
		}
		if len(rows) == 0 {
			break
		}
		after = &rows[len(rows)-1]
		ids := make([]uuid.UUID, 0, len(rows))
		for _, row := range rows {
			ids, created[row.id] = append(ids, row.id), row.createdAt
		}
		contacts, err := l.Contacts(ctx, mid, ids)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if contact, ok := contacts[id]; ok && contact.matches(query) {
				found = append(found, contact)
			}
		}
		if len(rows) < batch {
			break
		}
	}
	found, err := eligible.contacts(ctx, found)
	if err != nil {
		return nil, err
	}
	return ranked(found, created, query, limit), nil
}

// searchDirectories keeps each directory's matches that are the merchant's
// customers it may name; a directory with more matches than it reads in
// full may hide one.
func (l Live) searchDirectories(ctx context.Context, mid billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error) {
	searched, err := l.searched(ctx, mid)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	created := map[uuid.UUID]time.Time{}
	truncated := false
	for _, issuer := range searched {
		for _, src := range l.sources(mid, issuer) {
			if src.lookup == nil {
				continue
			}
			matches, err := src.lookup.Search(ctx, query, searchWindow+1)
			if err != nil {
				return nil, err
			}
			truncated = truncated || len(matches) > searchWindow
			contacts, rows, err := l.answered(ctx, mid, matches)
			if err != nil {
				return nil, err
			}
			for _, contact := range contacts {
				row, ok := rows[contact.CustomerID]
				if _, seen := created[contact.CustomerID]; ok && !seen && src.names(row) {
					created[contact.CustomerID] = row.createdAt
					ids = append(ids, contact.CustomerID)
				}
			}
		}
	}
	contacts, err := l.Contacts(ctx, mid, ids)
	if err != nil {
		return nil, err
	}
	var found []Contact
	for _, id := range ids {
		if contact, ok := contacts[id]; ok && contact.matches(query) {
			found = append(found, contact)
		}
	}
	found, err = eligible.contacts(ctx, found)
	if err != nil {
		return nil, err
	}
	if truncated && len(found) < limit {
		return nil, ErrSearchTooBroad
	}
	return ranked(found, created, query, limit), nil
}

// ranked is found with the contacts whose username or email is query first,
// then the newest customers, at most limit.
func ranked(found []Contact, created map[uuid.UUID]time.Time, query string, limit int) []Contact {
	slices.SortStableFunc(found, func(a, b Contact) int {
		if ea, eb := a.exact(query), b.exact(query); ea != eb {
			if ea {
				return -1
			}
			return 1
		}
		if order := created[b.CustomerID].Compare(created[a.CustomerID]); order != 0 {
			return order
		}
		return slices.Compare(b.CustomerID[:], a.CustomerID[:])
	})
	return found[:min(len(found), limit)]
}

// matches is the directory's search, applied to a contact it answered.
func (c Contact) matches(query string) bool {
	query = strings.ToLower(query)
	for _, v := range []string{c.Email, c.Username, c.Name} {
		if strings.Contains(strings.ToLower(v), query) {
			return true
		}
	}
	return false
}

// exact: the contact's username or email is query, ignoring case.
func (c Contact) exact(query string) bool {
	return strings.EqualFold(c.Username, query) || strings.EqualFold(c.Email, query)
}

// liveContact is a directory user whose id is a customer id: the host's
// subject UUID.
func liveContact(u userinfo.User) (Contact, bool) {
	id, err := uuid.Parse(strings.TrimSpace(u.ID))
	if err != nil {
		return Contact{}, false
	}
	return Contact{CustomerID: id, Email: strings.TrimSpace(u.Email), Name: strings.TrimSpace(u.Name), Username: strings.TrimSpace(u.Username)}, true
}

// Layered is a live directory with the merchant's kept copy behind it. A
// customer a live source names is read from that source alone; the copy names
// only the rest. The copy holds only what was declared or recorded for this
// merchant's own customers, so it never names a person for a merchant the
// live sources would not.
type Layered struct {
	Live Live
	Kept Directory
}

func (d Layered) Contacts(ctx context.Context, mid billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]Contact, error) {
	out, err := d.Live.Contacts(ctx, mid, ids)
	if err != nil {
		return nil, err
	}
	var rest []uuid.UUID
	for _, id := range ids {
		if _, named := out[id]; !named {
			rest = append(rest, id)
		}
	}
	if len(rest) == 0 {
		return out, nil
	}
	kept, err := d.Kept.Contacts(ctx, mid, rest)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, kept)
	return out, nil
}

// unnamed is the kept contacts no live source names.
func (d Layered) unnamed(ctx context.Context, mid billing.MerchantID, kept []Contact) ([]Contact, error) {
	if len(kept) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, len(kept))
	for i, c := range kept {
		ids[i] = c.CustomerID
	}
	live, err := d.Live.Contacts(ctx, mid, ids)
	if err != nil {
		return nil, err
	}
	var out []Contact
	for _, c := range kept {
		if _, named := live[c.CustomerID]; !named {
			out = append(out, c)
		}
	}
	return out, nil
}

// joined is live, then the kept contacts no live source names and live
// lacks.
func (d Layered) joined(ctx context.Context, mid billing.MerchantID, live, kept []Contact) ([]Contact, error) {
	kept, err := d.unnamed(ctx, mid, kept)
	if err != nil {
		return nil, err
	}
	seen := make(map[uuid.UUID]bool, len(live))
	for _, c := range live {
		seen[c.CustomerID] = true
	}
	out := live
	for _, c := range kept {
		if !seen[c.CustomerID] {
			seen[c.CustomerID] = true
			out = append(out, c)
		}
	}
	return out, nil
}

func (d Layered) Search(ctx context.Context, mid billing.MerchantID, query string, limit int) ([]Contact, error) {
	if limit < 1 {
		return nil, nil
	}
	live, err := d.Live.Search(ctx, mid, query, limit)
	if err != nil {
		return nil, err
	}
	kept, err := d.Kept.Search(ctx, mid, query, limit)
	if err != nil {
		return nil, err
	}
	out, err := d.joined(ctx, mid, live, kept)
	if err != nil {
		return nil, err
	}
	return out[:min(len(out), limit)], nil
}

// SearchCustomers ranks both answers together: an exact username or email
// first, then the newest customers. A live search too broad to answer is
// refused, whatever the copy holds.
func (d Layered) SearchCustomers(ctx context.Context, mid billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error) {
	if limit < 1 {
		return nil, nil
	}
	live, err := d.Live.SearchCustomers(ctx, mid, query, limit, eligible)
	if err != nil {
		return nil, err
	}
	kept, err := d.Kept.SearchCustomers(ctx, mid, query, limit, func(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
		names, err := d.Live.Contacts(ctx, mid, ids)
		if err != nil {
			return nil, err
		}
		var allowed map[uuid.UUID]bool
		if eligible != nil {
			allowed, err = eligible(ctx, ids)
			if err != nil {
				return nil, err
			}
		}
		unnamed := make(map[uuid.UUID]bool, len(ids))
		for _, id := range ids {
			if _, named := names[id]; !named && (eligible == nil || allowed[id]) {
				unnamed[id] = true
			}
		}
		return unnamed, nil
	})
	if err != nil {
		return nil, err
	}
	found := append(live, kept...)
	ids := make([]uuid.UUID, len(found))
	for i, c := range found {
		ids[i] = c.CustomerID
	}
	rows, err := d.Live.rowsOf(ctx, mid, ids)
	if err != nil {
		return nil, err
	}
	created := make(map[uuid.UUID]time.Time, len(rows))
	for id, row := range rows {
		created[id] = row.createdAt
	}
	return ranked(found, created, strings.TrimSpace(query), limit), nil
}

// Kept reads the built-in notifier's contacts (billing.customer_contacts).
type Kept struct{ DB *db.DB }

func (k Kept) Contacts(ctx context.Context, merchantID billing.MerchantID, ids []uuid.UUID) (map[uuid.UUID]Contact, error) {
	out := map[uuid.UUID]Contact{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := k.DB.Gen(ctx).ListCustomerContacts(ctx, gen.ListCustomerContactsParams{MerchantID: merchantID.UUID(), CustomerIds: ids})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if contact, ok := KeptContact(row); ok {
			out[row.CustomerID] = contact
		}
	}
	return out, nil
}

func (k Kept) Search(ctx context.Context, merchantID billing.MerchantID, query string, limit int) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit < 1 {
		return nil, nil
	}
	if limit > maxSearch {
		limit = maxSearch
	}
	rows, err := k.DB.ReadGen(ctx).SearchCustomerContacts(ctx, gen.SearchCustomerContactsParams{
		MerchantID: merchantID.UUID(), Pattern: "%" + likeEscaper.Replace(query) + "%", Query: query, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Contact, 0, len(rows))
	for _, row := range rows {
		if contact, ok := KeptContact(row); ok {
			out = append(out, contact)
		}
	}
	return out, nil
}

func (k Kept) SearchCustomers(ctx context.Context, merchantID billing.MerchantID, query string, limit int, eligible CustomerFilter) ([]Contact, error) {
	query = strings.TrimSpace(query)
	if query == "" || limit < 1 {
		return nil, nil
	}
	limit = min(limit, maxSearch)
	q := k.DB.ReadGen(ctx)
	params := gen.SearchCustomerContactsOfCustomersParams{
		MerchantID: merchantID.UUID(), Pattern: "%" + likeEscaper.Replace(query) + "%", Query: query,
	}
	var out []Contact
	batch := limit
	for offset := 0; ; {
		n := max(1, min(batch, customerScan-offset)) // At the budget, probe for one more candidate.
		params.RowLimit = int32(n)                   // #nosec G115 -- bounded by maxSearch
		params.RowOffset = int32(offset)             // #nosec G115 -- bounded by customerScan
		rows, err := q.SearchCustomerContactsOfCustomers(ctx, params)
		if err != nil {
			return nil, err
		}
		if offset+len(rows) > customerScan {
			return nil, ErrSearchTooBroad
		}
		found := make([]Contact, 0, len(rows))
		for _, row := range rows {
			if contact, ok := KeptContact(row); ok {
				found = append(found, contact)
			}
		}
		found, err = eligible.contacts(ctx, found)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
		if len(out) >= limit || len(rows) < n {
			return out[:min(len(out), limit)], nil
		}
		offset += n
		batch = liveBatch
	}
}

// Forget deletes the kept contacts of the merchant's customers of the
// issuers publishes names: their notices go to a publishing destination,
// which holds its own contacts. An erasure's mark, which holds none, stays.
func (k Kept) Forget(ctx context.Context, merchantID billing.MerchantID, publishes func(issuer string) (bool, error)) (int64, error) {
	q := k.DB.Gen(ctx)
	issuers, err := q.ListKeptContactIssuers(ctx, merchantID.UUID())
	if err != nil {
		return 0, err
	}
	var gone []string
	for _, issuer := range issuers {
		p, err := publishes(issuer)
		if err != nil {
			return 0, err
		}
		if p {
			gone = append(gone, issuer)
		}
	}
	if issuers = gone; len(issuers) == 0 {
		return 0, nil
	}
	return q.ForgetKeptContacts(ctx, gen.ForgetKeptContactsParams{MerchantID: merchantID.UUID(), Issuers: issuers})
}

// maxSearch bounds one search of the kept copy.
const maxSearch = 1000

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// KeptContact is a kept row as a contact; an erased one is none.
func KeptContact(row gen.BillingCustomerContact) (Contact, bool) {
	if row.Email == nil && row.DisplayName == nil && row.UserName == nil {
		return Contact{}, false
	}
	synced := row.UpdatedAt.UTC()
	return Contact{CustomerID: row.CustomerID, Email: deref(row.Email), Name: deref(row.DisplayName), Username: deref(row.UserName), SyncedAt: &synced}, true
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Claims are the contact claims of a verified access token (OpenID Connect
// Core §5.1): email with email_verified, name, preferred_username and
// updated_at. An empty or oversized one is absent and keeps the recorded
// value; an email counts only when verified.
type Claims struct {
	Email         string
	EmailVerified bool
	Name          string
	Username      string
	UpdatedAt     *time.Time
}

// Record keeps the contact a verified token claims for customer: a new
// contact at once, a kept one only when the claims are dated no earlier than
// it and differ, so a repeated token writes nothing. Undated claims replace
// only an undated contact: never an import's dated report, nor an erasure.
func (k Kept) Record(ctx context.Context, merchantID billing.MerchantID, customer uuid.UUID, c Claims) error {
	params := gen.RecordCustomerContactClaimsParams{
		MerchantID: merchantID.UUID(), CustomerID: customer,
		DisplayName: bounded(c.Name, 256), UserName: bounded(c.Username, 256), ClaimsUpdatedAt: c.UpdatedAt,
	}
	if email := bounded(c.Email, 320); c.EmailVerified && email != nil && strings.Contains(*email, "@") {
		params.Email = email
	}
	if params.Email == nil && params.DisplayName == nil && params.UserName == nil {
		return nil
	}
	return k.DB.Gen(ctx).RecordCustomerContactClaims(ctx, params)
}

// bounded is a claim the kept copy can hold: trimmed, nil when empty or
// longer than limit bytes.
func bounded(v string, limit int) *string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > limit {
		return nil
	}
	return &v
}

// ErrUsernameUnknown is a username no contact holds, or more than one does.
var ErrUsernameUnknown = errors.New("identity: no customer holds that username")

// Customers resolves a provider-supplied username (the CCBill username bridge)
// from a Directory within the merchant ctx is pinned to.
type Customers struct{ Directory Directory }

// holderSearch bounds the customers an exact lookup reads: they come
// ranked, those holding the value first.
const holderSearch = 50

// Holders are the contacts whose field (its username or email) is value,
// ignoring case: the merchant's customers holding it when any does, else
// the people the directory holds among the matches it reads in full; none
// when the merchant's customers cannot all be read. A search's first
// matches can all merely contain value.
func Holders(ctx context.Context, d Directory, mid billing.MerchantID, value string, field func(Contact) string) ([]Contact, error) {
	value = strings.TrimSpace(value)
	if value == "" || d == nil {
		return nil, nil
	}
	exact := func(found []Contact) []Contact {
		var out []Contact
		seen := map[uuid.UUID]bool{}
		for _, c := range found {
			if strings.EqualFold(strings.TrimSpace(field(c)), value) && !seen[c.CustomerID] {
				seen[c.CustomerID] = true
				out = append(out, c)
			}
		}
		return out
	}
	customers, err := d.SearchCustomers(ctx, mid, value, holderSearch, nil)
	if errors.Is(err, ErrSearchTooBroad) {
		// Its customers could not all be read: the holder is unknown, not
		// whoever of the whole directory holds it.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if held := exact(customers); len(held) > 0 {
		return held, nil
	}
	people, err := d.Search(ctx, mid, value, searchWindow+1)
	if err != nil {
		return nil, err
	}
	return exact(people), nil
}

// Username is a contact's username, as Holders reads it.
func Username(c Contact) string { return c.Username }

// Email is a contact's email, as Holders reads it.
func Email(c Contact) string { return c.Email }

// GetUserIDByUsername is the one customer whose contact holds username
// (case-insensitively).
func (c Customers) GetUserIDByUsername(ctx context.Context, username string) (string, error) {
	username = strings.TrimSpace(username)
	if username == "" || c.Directory == nil {
		return "", ErrUsernameUnknown
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return "", err
	}
	held, err := Holders(ctx, c.Directory, mid, username, Username)
	if err != nil {
		return "", err
	}
	if len(held) != 1 {
		return "", ErrUsernameUnknown
	}
	return held[0].CustomerID.String(), nil
}
