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

	items := make([]importItem, 0, total)
	uf := newImportUnionFind(total)
	seen := make(map[string]int, total*2)
	link := func(idx int, key string) {
		if first, ok := seen[key]; ok {
			uf.union(first, idx)
			return
		}
		seen[key] = idx
	}
	measure := func(section importSection, index int, v any) (int, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return 0, err
		}
		id := len(items)
		items = append(items, importItem{section: section, index: index, bytes: len(raw) + 1})
		return id, nil
	}

	for i, c := range book.Customers {
		id, err := measure(sectionCustomers, i, c)
		if err != nil {
			return nil, err
		}
		if !c.Customer.IsZero() {
			link(id, "cust:"+c.Customer.String())
		}
		if c.Contact != nil {
			if u := strings.ToLower(strings.TrimSpace(c.Contact.Username)); u != "" {
				link(id, "user:"+u)
			}
		}
	}
	for i, pm := range book.PaymentMethods {
		id, err := measure(sectionPaymentMethods, i, pm)
		if err != nil {
			return nil, err
		}
		if !pm.Customer.IsZero() {
			link(id, "cust:"+pm.Customer.String())
		}
		if pm.SourceID != "" {
			link(id, "pm:"+pm.SourceID)
		}
	}
	for i, pc := range book.PSPCustomers {
		id, err := measure(sectionPSPCustomers, i, pc)
		if err != nil {
			return nil, err
		}
		if !pc.Customer.IsZero() {
			link(id, "cust:"+pc.Customer.String())
		}
		if pc.SourceID != "" {
			link(id, "pc:"+pc.SourceID)
		}
	}
	for i, s := range book.Subscriptions {
		id, err := measure(sectionSubscriptions, i, s)
		if err != nil {
			return nil, err
		}
		if !s.Customer.IsZero() {
			link(id, "cust:"+s.Customer.String())
		}
		if s.SourceID != "" {
			link(id, "sub:"+s.SourceID)
		}
		if ref := strings.TrimSpace(s.RailSubscriptionID); ref != "" {
			psp := s.PSP
			if psp.IsZero() {
				psp = book.DefaultPSP
			}
			link(id, "subref:"+strings.ToLower(strings.TrimSpace(string(s.Rail)))+":"+psp.String()+":"+ref)
		}
	}
	for i, g := range book.AdminGrants {
		id, err := measure(sectionAdminGrants, i, g)
		if err != nil {
			return nil, err
		}
		if !g.Customer.IsZero() {
			link(id, "cust:"+g.Customer.String())
		}
		if g.SourceID != "" {
			link(id, "grant:"+g.SourceID)
		}
	}
	for i, p := range book.Purchases {
		id, err := measure(sectionPurchases, i, p)
		if err != nil {
			return nil, err
		}
		if !p.Customer.IsZero() {
			link(id, "cust:"+p.Customer.String())
		}
		if p.SourceID != "" {
			link(id, "purchase:"+p.SourceID)
		}
	}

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
	return pages, nil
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
