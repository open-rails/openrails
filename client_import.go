package openrails

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
)

// importHTTPPageMaxBytes keeps every HTTP POST /v1/billing-import request well
// under the server's 1 MiB body limit while leaving generous margin for JSON
// encoding overhead.
const importHTTPPageMaxBytes = 512 << 10

// importHTTPPageMaxRows bounds how many rows one HTTP page carries so both the
// request and the BillingImportResult response stay well below 1 MiB.
const importHTTPPageMaxRows = 1000

// importEnvelopeOverhead covers the six slice keys and punctuation in
// billing.DeclaredBilling ("customers":[], "payment_methods":[], ...).
const importEnvelopeOverhead = 160

func (g Merchant) importHTTP(ctx context.Context, book billing.DeclaredBilling) (*billing.BillingImportResult, error) {
	pages, err := splitDeclaredBilling(book, importHTTPPageMaxBytes, importHTTPPageMaxRows)
	if err != nil {
		return nil, fmt.Errorf("openrails: split billing import: %w", err)
	}
	if len(pages) == 1 {
		return call[*billing.BillingImportResult](ctx, g.c, "POST /v1/billing-import", nil, "", pages[0])
	}
	results := make([]*billing.BillingImportResult, 0, len(pages))
	for _, page := range pages {
		res, err := call[*billing.BillingImportResult](ctx, g.c, "POST /v1/billing-import", nil, "", page)
		if err != nil {
			return nil, err
		}
		results = append(results, res)
	}
	return mergeBillingImportResults(results), nil
}

type importSection uint8

const (
	sectionCustomers importSection = iota
	sectionPaymentMethods
	sectionPSPCustomers
	sectionSubscriptions
	sectionAdminGrants
	sectionPurchases
)

type importItem struct {
	section importSection
	index   int
	bytes   int
}

type importUnionFind struct {
	parent []int
}

func newImportUnionFind(n int) *importUnionFind {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	return &importUnionFind{parent: p}
}

func (u *importUnionFind) find(x int) int {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *importUnionFind) union(a, b int) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		if ra < rb {
			u.parent[rb] = ra
		} else {
			u.parent[ra] = rb
		}
	}
}

type importBookIndexer struct {
	items []importItem
	uf    *importUnionFind
	seen  map[string]int
}

func (idx *importBookIndexer) link(itemID int, key string) {
	if first, ok := idx.seen[key]; ok {
		idx.uf.union(first, itemID)
		return
	}
	idx.seen[key] = itemID
}

func indexImportSection[T any](idx *importBookIndexer, section importSection, rows []T, linkKeys func(T, func(string))) error {
	for i, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		id := len(idx.items)
		idx.items = append(idx.items, importItem{section: section, index: i, bytes: len(raw) + 1})
		linkKeys(row, func(key string) { idx.link(id, key) })
	}
	return nil
}

// splitDeclaredBilling splits book into HTTP-sized pages, keeping rows that
// interact within one book (same customer, same source id, same provider
// subscription identity, or same contact username) together whenever their
// group fits in a single page. Oversized groups split in dependency order.
func splitDeclaredBilling(book billing.DeclaredBilling, maxBytes, maxRows int) ([]billing.DeclaredBilling, error) {
	total := len(book.Customers) + len(book.PaymentMethods) + len(book.PSPCustomers) +
		len(book.Subscriptions) + len(book.AdminGrants) + len(book.Purchases)
	if total == 0 {
		return []billing.DeclaredBilling{book}, nil
	}
	if total <= maxRows {
		raw, err := json.Marshal(book)
		if err != nil {
			return nil, err
		}
		if len(raw) <= maxBytes {
			return []billing.DeclaredBilling{book}, nil
		}
	}

	env, err := json.Marshal(billing.DeclaredBilling{AsOf: book.AsOf, DefaultPSP: book.DefaultPSP})
	if err != nil {
		return nil, err
	}
	baseBytes := len(env) + importEnvelopeOverhead

	idx := &importBookIndexer{
		items: make([]importItem, 0, total),
		uf:    newImportUnionFind(total),
		seen:  make(map[string]int, total*2),
	}
	linkCustomer := func(c billing.CustomerID, add func(string)) {
		if !c.IsZero() {
			add("cust:" + c.String())
		}
	}
	if err := indexImportSection(idx, sectionCustomers, book.Customers, func(c billing.DeclaredCustomer, add func(string)) {
		linkCustomer(c.Customer, add)
		if c.Contact != nil {
			if u := strings.ToLower(strings.TrimSpace(c.Contact.Username)); u != "" {
				add("user:" + u)
			}
		}
	}); err != nil {
		return nil, err
	}
	if err := indexImportSection(idx, sectionPaymentMethods, book.PaymentMethods, func(pm billing.DeclaredPaymentMethod, add func(string)) {
		linkCustomer(pm.Customer, add)
		if pm.SourceID != "" {
			add("pm:" + pm.SourceID)
		}
	}); err != nil {
		return nil, err
	}
	if err := indexImportSection(idx, sectionPSPCustomers, book.PSPCustomers, func(pc billing.DeclaredPSPCustomer, add func(string)) {
		linkCustomer(pc.Customer, add)
		if pc.SourceID != "" {
			add("pc:" + pc.SourceID)
		}
	}); err != nil {
		return nil, err
	}
	if err := indexImportSection(idx, sectionSubscriptions, book.Subscriptions, func(s billing.DeclaredSubscription, add func(string)) {
		linkCustomer(s.Customer, add)
		if s.SourceID != "" {
			add("sub:" + s.SourceID)
		}
		if ref := strings.TrimSpace(s.RailSubscriptionID); ref != "" {
			psp := s.PSP
			if psp.IsZero() {
				psp = book.DefaultPSP
			}
			add("subref:" + strings.ToLower(strings.TrimSpace(string(s.Rail))) + ":" + psp.String() + ":" + ref)
		}
	}); err != nil {
		return nil, err
	}
	if err := indexImportSection(idx, sectionAdminGrants, book.AdminGrants, func(g billing.DeclaredAdminGrant, add func(string)) {
		linkCustomer(g.Customer, add)
		if g.SourceID != "" {
			add("grant:" + g.SourceID)
		}
	}); err != nil {
		return nil, err
	}
	if err := indexImportSection(idx, sectionPurchases, book.Purchases, func(p billing.DeclaredPurchase, add func(string)) {
		linkCustomer(p.Customer, add)
		if p.SourceID != "" {
			add("purchase:" + p.SourceID)
		}
	}); err != nil {
		return nil, err
	}

	return packImportPages(book, idx.items, idx.uf, baseBytes, maxBytes, maxRows), nil
}

func packImportPages(book billing.DeclaredBilling, items []importItem, uf *importUnionFind, baseBytes, maxBytes, maxRows int) []billing.DeclaredBilling {
	type component struct {
		items []importItem
		bytes int
	}
	compIndex := make(map[int]int)
	var comps []component
	for i, it := range items {
		root := uf.find(i)
		ci, ok := compIndex[root]
		if !ok {
			ci = len(comps)
			compIndex[root] = ci
			comps = append(comps, component{})
		}
		comps[ci].items = append(comps[ci].items, it)
		comps[ci].bytes += it.bytes
	}

	newPage := func() billing.DeclaredBilling {
		return billing.DeclaredBilling{AsOf: book.AsOf, DefaultPSP: book.DefaultPSP}
	}
	appendItem := func(page *billing.DeclaredBilling, it importItem) {
		switch it.section {
		case sectionCustomers:
			page.Customers = append(page.Customers, book.Customers[it.index])
		case sectionPaymentMethods:
			page.PaymentMethods = append(page.PaymentMethods, book.PaymentMethods[it.index])
		case sectionPSPCustomers:
			page.PSPCustomers = append(page.PSPCustomers, book.PSPCustomers[it.index])
		case sectionSubscriptions:
			page.Subscriptions = append(page.Subscriptions, book.Subscriptions[it.index])
		case sectionAdminGrants:
			page.AdminGrants = append(page.AdminGrants, book.AdminGrants[it.index])
		case sectionPurchases:
			page.Purchases = append(page.Purchases, book.Purchases[it.index])
		}
	}

	var pages []billing.DeclaredBilling
	cur := newPage()
	curBytes, curRows := baseBytes, 0
	flush := func() {
		if curRows == 0 {
			return
		}
		pages = append(pages, cur)
		cur = newPage()
		curBytes, curRows = baseBytes, 0
	}

	for _, c := range comps {
		rows := len(c.items)
		if curRows > 0 && (curBytes+c.bytes > maxBytes || curRows+rows > maxRows) {
			flush()
		}
		if baseBytes+c.bytes <= maxBytes && rows <= maxRows {
			for _, it := range c.items {
				appendItem(&cur, it)
			}
			curBytes += c.bytes
			curRows += rows
			continue
		}
		// One connected group exceeds a single page: split its rows in section
		// order (customers -> cards/psp customers -> subscriptions/grants/purchases).
		for _, it := range c.items {
			if curRows > 0 && (curBytes+it.bytes > maxBytes || curRows+1 > maxRows) {
				flush()
			}
			appendItem(&cur, it)
			curBytes += it.bytes
			curRows++
		}
	}
	flush()
	return pages
}

func mergeBillingImportResults(pages []*billing.BillingImportResult) *billing.BillingImportResult {
	out := &billing.BillingImportResult{
		Imported: []string{},
		Updated:  []string{},
		Skipped:  []string{},
		Blocked:  []string{},
		Reasons:  map[string]string{},
	}
	for _, p := range pages {
		if p == nil {
			continue
		}
		out.Imported = append(out.Imported, p.Imported...)
		out.Updated = append(out.Updated, p.Updated...)
		out.Skipped = append(out.Skipped, p.Skipped...)
		out.Blocked = append(out.Blocked, p.Blocked...)
		for k, v := range p.Reasons {
			out.Reasons[k] = v
		}
	}
	slices.Sort(out.Imported)
	slices.Sort(out.Updated)
	slices.Sort(out.Skipped)
	slices.Sort(out.Blocked)
	return out
}
