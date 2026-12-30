//go:build integration

package serverfixture_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/authkit/iam"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/server"
)

func hostPaymentAssets(path string) fs.FS {
	if path == "" {
		return nil
	}
	return os.DirFS(path)
}

// Controls call only the public trusted-host API. They are a parent-process
// bridge, not replacement authorization or an alternate business data path.
func hostCommand(t *testing.T, srv *server.Server, clock *clockwork.FakeClock, cmd command) answer {
	var result any
	var err error
	mid, _ := billing.ParseMerchantID(cmd.Merchant)
	switch cmd.Op {
	case "new-directory":
		apps, listErr := srv.AuthKit().RemoteApps().List(t.Context(), iam.GroupByID(mid.String()), iam.PageRequest{})
		if listErr != nil {
			return answer{Error: listErr.Error()}
		}
		app := apps.Items[0]
		app.ID = ""
		app.Issuer = cmd.ID
		app, err = srv.AuthKit().RemoteApps().Upsert(t.Context(), iam.SystemIdentity(), iam.GroupByID(mid.String()), app)
		if err == nil {
			owner, _ := server.MerchantRole("owner")
			result, err = srv.AuthKit().APIKeys().Create(t.Context(), iam.SystemIdentity(), iam.GroupByID(mid.String()), iam.NewAPIKey{Name: "other issuer", Role: owner, ProvisionsFor: app.ID})
		}
	case "trust-application":
		// The operator declares an application in the merchant's group (or
		// root's): Body is the registration.
		var app iam.RemoteApplication
		if err = json.Unmarshal(cmd.Body, &app); err != nil {
			break
		}
		group := iam.RootGroup()
		if cmd.Merchant != "root" {
			group = iam.GroupByID(mid.String())
		}
		app.Enabled = true
		result, err = srv.AuthKit().RemoteApps().Upsert(t.Context(), iam.SystemIdentity(), group, app)
	case "refusals":
		// What the configuration does not serve, as the engine's probe
		// reports it to the operator.
		out := map[string]string{}
		for _, p := range srv.Engine().Probes() {
			if p.Name == "openrails_configuration" {
				if err := p.Check(t.Context()); err != nil {
					out["configuration"] = err.Error()
				}
			}
		}
		result = out
	case "revoke-directory-key":
		err = srv.AuthKit().APIKeys().Revoke(t.Context(), iam.SystemIdentity(), iam.GroupByID(mid.String()), cmd.ID)
		result = true
	case "host-membership":
		role, _ := server.MerchantRole("owner")
		_, err = srv.AuthKit().Groups().SetRole(t.Context(), iam.SystemIdentity(), iam.GroupByID(mid.String()), iam.UserSubject(cmd.ID), role)
		result = true
	case "host-key":
		role, _ := server.MerchantRole("owner")
		result, err = srv.AuthKit().APIKeys().Create(t.Context(), iam.SystemIdentity(), iam.GroupByID(mid.String()), iam.NewAPIKey{Name: "lifecycle", Role: role})
	case "host-concurrent-renames":
		var requests []struct {
			Merchant billing.MerchantID
			Name     string
		}
		if err = json.Unmarshal(cmd.Body, &requests); err != nil {
			break
		}
		outcomes := make([]answer, len(requests))
		var wg sync.WaitGroup
		gate := make(chan struct{})
		for i, request := range requests {
			wg.Add(1)
			go func(i int, mid billing.MerchantID, name string) {
				defer wg.Done()
				<-gate
				value, e := srv.RenameMerchant(t.Context(), mid, billing.RenameMerchantParams{Name: name})
				outcomes[i] = answer{Result: value}
				if e != nil {
					outcomes[i].Error = e.Error()
				}
			}(i, request.Merchant, request.Name)
		}
		close(gate)
		wg.Wait()
		result = outcomes
	case "host-user":
		// A user with the email ID, verified only when Account says so.
		u, e := srv.AuthKit().Users().Create(t.Context(), iam.NewUser{Email: cmd.ID, Username: strings.Split(cmd.ID, "@")[0], Password: "Fixture-account-pass-9", EmailVerified: cmd.Account == "verified"})
		result, err = u.ID, e
	case "host-concurrent-provisions":
		var requests []billing.ProvisionMerchantParams
		if err = json.Unmarshal(cmd.Body, &requests); err != nil {
			break
		}
		outcomes := make([]answer, len(requests))
		var wg sync.WaitGroup
		gate := make(chan struct{})
		// A claim stalled on the pool fails here, not at the test's deadline.
		claims, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		for i, request := range requests {
			wg.Add(1)
			go func(i int, p billing.ProvisionMerchantParams) {
				defer wg.Done()
				<-gate
				value, e := srv.ProvisionMerchant(claims, p)
				outcomes[i] = answer{Result: value}
				if e != nil {
					outcomes[i].Error = e.Error()
				}
			}(i, request)
		}
		close(gate)
		wg.Wait()
		result = outcomes
	case "host-provision":
		var p billing.ProvisionMerchantParams
		err = json.Unmarshal(cmd.Body, &p)
		if err == nil {
			result, err = srv.ProvisionMerchant(t.Context(), p)
		}
	case "host-get":
		result, err = srv.GetMerchant(t.Context(), mid)
	case "host-list":
		var p billing.MerchantListParams
		err = json.Unmarshal(cmd.Body, &p)
		if err == nil {
			result, err = srv.ListMerchants(t.Context(), p)
		}
	case "host-merchants-for-subject":
		// The hosted portal's merchants for the AuthKit user ID.
		result, err = srv.ListMerchantsForSubject(t.Context(), cmd.ID)
	case "host-find":
		var id billing.MerchantID
		var name string
		id, name, err = srv.MerchantByName(t.Context(), cmd.ID)
		result = map[string]any{"id": id, "name": name}
	case "host-rename":
		var p billing.RenameMerchantParams
		err = json.Unmarshal(cmd.Body, &p)
		switch {
		case err != nil:
		case cmd.Account != "":
			result, err = srv.RenameUserMerchant(t.Context(), mid, cmd.Account, p)
		default:
			result, err = srv.RenameMerchant(t.Context(), mid, p)
		}
	case "host-writes":
		// The operator sets a merchant's provider writes (ID), as
		// `openrails merchant writes` does: a new merchant is readonly.
		shop, merr := srv.Engine().Merchant(mid)
		if err = merr; err == nil {
			result, err = shop.Merchant().UpdateControls(t.Context(), ops.UpdateMerchantControlsParams{Writes: catalog.Value(ops.ProviderWrites(cmd.ID)), Reason: "critical operator"})
		}
	case "host-delete":
		result, err = srv.DeleteMerchant(t.Context(), mid)
	case "host-restore":
		result, err = srv.RestoreMerchant(t.Context(), mid)
	case "host-unused":
		var p billing.UnusedMerchantListParams
		err = json.Unmarshal(cmd.Body, &p)
		if err == nil {
			result, err = srv.ListUnusedMerchants(t.Context(), p)
		}
	case "host-delete-unused":
		result, err = srv.DeleteUnusedMerchant(t.Context(), mid, cmd.ID)
	case "host-complete-group-deletions":
		result, err = srv.CompletePendingGroupDeletions(t.Context(), 100)
	case "host-group":
		// The merchant's AuthKit group as AuthKit holds it, a deleted one
		// with its deleted_at.
		result, err = srv.AuthKit().Groups().Get(t.Context(), iam.GroupByID(mid.String()))
	case "host-memberships":
		result, err = srv.ListUserMerchants(t.Context(), cmd.ID)
	case "server-list-psps":
		var p billing.PSPListParams
		if err = json.Unmarshal(cmd.Body, &p); err == nil {
			result, err = srv.ListPSPs(t.Context(), mid, p)
		}
	case "server-create-psp":
		var p billing.CreatePSPParams
		if err = json.Unmarshal(cmd.Body, &p); err == nil {
			result, err = srv.CreatePSP(t.Context(), mid, p)
		}
	case "server-update-psp":
		var p billing.UpdatePSPParams
		var id billing.PSPID
		if id, err = billing.ParsePSPID(cmd.ID); err == nil {
			if err = json.Unmarshal(cmd.Body, &p); err == nil {
				result, err = srv.UpdatePSP(t.Context(), mid, id, p)
			}
		}
	case "wallet-methods":
		var in walletCall
		if err = json.Unmarshal(cmd.Body, &in); err == nil {
			result, err = srv.WalletPaymentMethods(t.Context(), mid, in.Customer, in.IDs)
		}
	case "wallet-remove":
		var in walletCall
		if err = json.Unmarshal(cmd.Body, &in); err == nil {
			err = srv.RemoveWalletPaymentMethod(t.Context(), mid, in.Customer, in.ID, in.Invoker)
			result = true
		}
	case "wallet-receipt":
		var in walletCall
		if err = json.Unmarshal(cmd.Body, &in); err == nil {
			result, err = srv.WalletPaymentReceipt(t.Context(), mid, in.Invoice, in.Key)
		}
	case "held-mail-summary":
		result, err = srv.GetHeldMailSummary(t.Context(), mid)
	case "held-mail-list":
		var p server.HeldMailListParams
		if err = json.Unmarshal(cmd.Body, &p); err == nil {
			result, err = srv.ListHeldMail(t.Context(), mid, p)
		}
	case "held-mail-release":
		var p server.ReleaseHeldMailParams
		if err = json.Unmarshal(cmd.Body, &p); err == nil {
			result, err = srv.ReleaseHeldMail(t.Context(), mid, p)
		}
	case "held-mail-discard":
		var p server.DiscardHeldMailParams
		if err = json.Unmarshal(cmd.Body, &p); err == nil {
			result, err = srv.DiscardHeldMail(t.Context(), mid, p)
		}
	case "unlock-admin":
		err = srv.UnlockAdminLockout(t.Context(), cmd.ID)
		result = err == nil
	case "advance":
		var duration time.Duration
		duration, err = time.ParseDuration(cmd.ID)
		if err == nil {
			clock.Advance(duration)
			result = clock.Now()
		}
	default:
		return answer{Error: "unknown fixture command"}
	}
	if err != nil {
		out := answer{Error: err.Error()}
		var refusal *billing.StatusError
		if errors.As(err, &refusal) {
			out.Code, out.Status = refusal.Code, refusal.Status
		}
		return out
	}
	return answer{Result: result}
}

// walletCall is the arguments of a wallet command.
type walletCall struct {
	Customer billing.CustomerID
	IDs      []billing.PaymentMethodID
	ID       billing.PaymentMethodID
	Invoker  *auth.Invoker
	Invoice  billing.InvoiceID
	Key      string
}
