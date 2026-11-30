package controlplane

import (
	"context"
	"errors"

	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/authkit/userinfo"

	"github.com/open-rails/openrails/billing"
)

// Customers is merchant mid's customers of issuer as AuthKit knows them,
// keyed by their subject, the customer's id: a trusted issuer's are those it
// pushed over SCIM or whose tokens carried contact claims, in the merchant's
// group; the merchant's own ("") are assertedCustomers. This AuthKit's users
// are Accounts.
func (c *ControlPlane) Customers(mid billing.MerchantID, issuer string) userinfo.Lookup {
	if issuer == "" {
		return assertedCustomers{c: c, mid: mid}
	}
	return c.client.RemoteUserInfo(iam.GroupByID(mid.String()), issuer)
}

// Accounts are this AuthKit's users, every merchant's to sign in with.
func (c *ControlPlane) Accounts() userinfo.Lookup { return c.client.UserInfo() }

// assertedCustomers are the merchant's own customers its applications name in
// assertions (RFC 7523), whom AuthKit keeps under the application's issuer. A
// customer two applications hold differently is absent: which one names it is
// unknown.
type assertedCustomers struct {
	c   *ControlPlane
	mid billing.MerchantID
}

func (o assertedCustomers) Get(ctx context.Context, ids []string) (map[string]userinfo.User, error) {
	issuers, err := o.c.TrustedIssuers(ctx, o.mid)
	if err != nil {
		return nil, err
	}
	held := map[string]userinfo.User{}
	ambiguous := map[string]bool{}
	for _, issuer := range issuers {
		found, err := o.c.client.RemoteUserInfo(iam.GroupByID(o.mid.String()), issuer).Get(ctx, ids)
		if err != nil {
			return nil, err
		}
		for id, u := range found {
			if prior, ok := held[id]; ok && prior != u {
				ambiguous[id] = true
			}
			held[id] = u
		}
	}
	for id := range ambiguous {
		delete(held, id)
	}
	return held, nil
}

func (o assertedCustomers) Search(ctx context.Context, query string, limit int) ([]userinfo.User, error) {
	issuers, err := o.c.TrustedIssuers(ctx, o.mid)
	if err != nil {
		return nil, err
	}
	var out []userinfo.User
	seen := map[string]int{}
	ambiguous := map[string]bool{}
	for _, issuer := range issuers {
		found, err := o.c.client.RemoteUserInfo(iam.GroupByID(o.mid.String()), issuer).Search(ctx, query, limit)
		if err != nil {
			return nil, err
		}
		for _, u := range found {
			if i, ok := seen[u.ID]; ok {
				ambiguous[u.ID] = ambiguous[u.ID] || out[i] != u
				continue
			}
			seen[u.ID] = len(out)
			out = append(out, u)
		}
	}
	kept := out[:0]
	for _, u := range out {
		if !ambiguous[u.ID] {
			kept = append(kept, u)
		}
	}
	return kept[:min(len(kept), limit)], nil
}

// TrustedIssuers are the issuers merchant mid's group trusts.
func (c *ControlPlane) TrustedIssuers(ctx context.Context, mid billing.MerchantID) ([]string, error) {
	if c == nil || c.Core() == nil {
		return nil, ErrNoControlPlane
	}
	var out []string
	for app, err := range iam.All(func(p iam.PageRequest) (iam.ListPage[iam.RemoteApplication], error) {
		return c.client.ListRemoteApplications(ctx, iam.GroupByID(mid.String()), p)
	}) {
		if errors.Is(err, iam.ErrGroupNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, app.Issuer)
	}
	return out, nil
}
