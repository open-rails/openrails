package openrails

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/stretchr/testify/require"
)

func TestSplitDeclaredBillingBoundsAndAffinity(t *testing.T) {
	asOf := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	mid := billing.PSPRef{Key: "ccbill"}
	priceID := billing.PriceID("pro:monthly:v1")

	t.Run("empty-book-stays-one-page", func(t *testing.T) {
		book := billing.DeclaredBilling{AsOf: asOf, DefaultPSP: mid}
		pages, err := splitDeclaredBilling(book, importHTTPPageMaxBytes, importHTTPPageMaxRows)
		require.NoError(t, err)
		require.Len(t, pages, 1)
	})

	t.Run("large-book-over-1mib-splits-under-cap", func(t *testing.T) {
		const members = 3000
		book := billing.DeclaredBilling{
			AsOf:          asOf,
			DefaultPSP:    mid,
			Customers:     make([]billing.DeclaredCustomer, 0, members),
			Subscriptions: make([]billing.DeclaredSubscription, 0, members),
		}
		for i := range members {
			cid := billing.CustomerID(uuid.New())
			created := asOf.Add(-time.Duration(i+1) * time.Hour)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{
				Customer:  cid,
				CreatedAt: &created,
				Contact: &billing.DeclaredContact{
					Email:    fmt.Sprintf("member-%05d@example.test", i),
					Username: fmt.Sprintf("member_%05d", i),
					Name:     fmt.Sprintf("Member %05d", i),
				},
			})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
				SourceID:           fmt.Sprintf("ccbill-sub-%05d-%s", i, cid.String()),
				Customer:           cid,
				Price:              priceID,
				Rail:               billing.RailCCBill,
				RailSubscriptionID: fmt.Sprintf("9000000%05d", i),
				StartedAt:          &created,
			})
		}
		fullRaw, err := json.Marshal(book)
		require.NoError(t, err)
		require.Greater(t, len(fullRaw), 1<<20, "fixture must exceed 1 MiB")

		pages, err := splitDeclaredBilling(book, importHTTPPageMaxBytes, importHTTPPageMaxRows)
		require.NoError(t, err)
		require.Greater(t, len(pages), 1)

		seenCustomers := map[billing.CustomerID]int{}
		seenSubs := map[string]int{}
		for pi, p := range pages {
			require.True(t, p.AsOf.Equal(asOf))
			require.Equal(t, mid, p.DefaultPSP)
			raw, err := json.Marshal(p)
			require.NoError(t, err)
			require.LessOrEqual(t, len(raw), importHTTPPageMaxBytes, "page %d exceeds maxBytes", pi)
			rows := len(p.Customers) + len(p.PaymentMethods) + len(p.PSPCustomers) + len(p.Subscriptions) + len(p.AdminGrants) + len(p.Purchases)
			require.LessOrEqual(t, rows, importHTTPPageMaxRows, "page %d exceeds maxRows", pi)
			for _, c := range p.Customers {
				seenCustomers[c.Customer] = pi
			}
			for _, s := range p.Subscriptions {
				seenSubs[s.SourceID] = pi
				require.Equal(t, pi, seenCustomers[s.Customer], "customer and subscription must land on the same page")
			}
		}
		require.Len(t, seenCustomers, members)
		require.Len(t, seenSubs, members)
	})

	t.Run("conflicting-provider-sub-and-duplicate-username-stay-together", func(t *testing.T) {
		c1 := billing.CustomerID(uuid.New())
		c2 := billing.CustomerID(uuid.New())
		c3 := billing.CustomerID(uuid.New())
		c4 := billing.CustomerID(uuid.New())
		book := billing.DeclaredBilling{
			AsOf:       asOf,
			DefaultPSP: mid,
			Customers: []billing.DeclaredCustomer{
				{Customer: c1, Contact: &billing.DeclaredContact{Username: "SameName"}},
				{Customer: c2, Contact: &billing.DeclaredContact{Username: "samename"}},
				{Customer: c3},
				{Customer: c4},
			},
			Subscriptions: []billing.DeclaredSubscription{
				{SourceID: "dup-a", Customer: c3, Price: priceID, Rail: billing.RailCCBill, RailSubscriptionID: "sub-shared"},
				{SourceID: "dup-b", Customer: c4, Price: priceID, Rail: billing.RailCCBill, RailSubscriptionID: "sub-shared"},
			},
		}
		// Force tight row budget (4 rows per page) so unrelated components split.
		pages, err := splitDeclaredBilling(book, 64<<10, 4)
		require.NoError(t, err)
		require.Len(t, pages, 2)

		pageOfCustomer := map[billing.CustomerID]int{}
		pageOfSub := map[string]int{}
		for pi, p := range pages {
			for _, c := range p.Customers {
				pageOfCustomer[c.Customer] = pi
			}
			for _, s := range p.Subscriptions {
				pageOfSub[s.SourceID] = pi
			}
		}
		require.Equal(t, pageOfCustomer[c1], pageOfCustomer[c2], "duplicate usernames stay in one page")
		require.Equal(t, pageOfSub["dup-a"], pageOfSub["dup-b"], "same rail_subscription_id rows stay in one page")
	})

	t.Run("oversized-single-customer-splits-in-dependency-order", func(t *testing.T) {
		cid := billing.CustomerID(uuid.New())
		book := billing.DeclaredBilling{
			AsOf:       asOf,
			DefaultPSP: mid,
			Customers:  []billing.DeclaredCustomer{{Customer: cid}},
			PaymentMethods: []billing.DeclaredPaymentMethod{
				{SourceID: "pm-1", Customer: cid, Rail: billing.RailNMI, RailCustomerRef: "v1", RailMethodRef: "b1"},
			},
		}
		for i := range 10 {
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
				SourceID:           fmt.Sprintf("sub-%02d", i),
				Customer:           cid,
				Price:              priceID,
				Rail:               billing.RailCCBill,
				RailSubscriptionID: fmt.Sprintf("99%04d", i),
			})
		}
		pages, err := splitDeclaredBilling(book, 64<<10, 4)
		require.NoError(t, err)
		require.Len(t, pages, 3)
		require.Len(t, pages[0].Customers, 1, "customer lands on first page")
		require.Len(t, pages[0].PaymentMethods, 1, "payment method lands before overflow subscriptions")
		totalSubs := 0
		for _, p := range pages {
			totalSubs += len(p.Subscriptions)
		}
		require.Equal(t, 10, totalSubs)
	})
}

func TestMerchantImportHTTPPaging(t *testing.T) {
	mid := billing.MerchantID(uuid.New())
	asOf := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	var calls atomic.Int32
	var maxBodySeen atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/v1/billing-import", r.URL.Path)
		raw, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if int64(len(raw)) > maxBodySeen.Load() {
			maxBodySeen.Store(int64(len(raw)))
		}
		require.LessOrEqual(t, len(raw), 1<<20, "each HTTP page must stay under 1 MiB")
		calls.Add(1)

		var page billing.DeclaredBilling
		require.NoError(t, json.Unmarshal(raw, &page))
		res := billing.BillingImportResult{
			Imported: make([]string, 0, len(page.Subscriptions)),
			Updated:  []string{},
			Skipped:  []string{},
			Blocked:  []string{},
			Reasons:  map[string]string{},
		}
		for _, s := range page.Subscriptions {
			res.Imported = append(res.Imported, s.SourceID)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(merchant.BoundHeader, mid.String())
		_ = json.NewEncoder(w).Encode(res)
	}))
	defer srv.Close()

	remote, err := NewRemote(srv.URL, RemoteOptions{
		Credentials: map[billing.MerchantID]RemoteCredential{mid: {APIKey: "test-key"}},
	})
	require.NoError(t, err)
	defer func() { _ = remote.Close(context.Background()) }()
	client, err := remote.Merchant(mid)
	require.NoError(t, err)

	const count = 4000
	book := billing.DeclaredBilling{
		AsOf:          asOf,
		DefaultPSP:    billing.PSPRef{Key: "ccbill"},
		Customers:     make([]billing.DeclaredCustomer, 0, count),
		Subscriptions: make([]billing.DeclaredSubscription, 0, count),
	}
	want := make([]string, 0, count)
	for i := range count {
		cid := billing.CustomerID(uuid.New())
		src := fmt.Sprintf("ccbill-row-%05d-%s", i, cid.String())
		want = append(want, src)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{
			Customer: cid,
			Contact:  &billing.DeclaredContact{Email: fmt.Sprintf("u%05d@example.test", i), Name: fmt.Sprintf("User %05d", i)},
		})
		book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
			SourceID:           src,
			Customer:           cid,
			Price:              billing.PriceID("pro:ccbill:v1"),
			Rail:               billing.RailCCBill,
			RailSubscriptionID: fmt.Sprintf("88000%05d", i),
		})
	}
	fullRaw, err := json.Marshal(book)
	require.NoError(t, err)
	require.Greater(t, len(fullRaw), 1<<20, "book must exceed 1 MiB")

	res, err := client.Merchant().Import(context.Background(), book)
	require.NoError(t, err)
	require.Greater(t, calls.Load(), int32(1), "large book must span multiple HTTP requests")
	require.LessOrEqual(t, maxBodySeen.Load(), int64(importHTTPPageMaxBytes))
	require.Len(t, res.Imported, count)
	require.Empty(t, res.Blocked)
	require.Equal(t, want[0], res.Imported[0])
	require.Equal(t, want[count-1], res.Imported[count-1])
}
