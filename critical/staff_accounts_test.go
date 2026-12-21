//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/helpers/smtp/smtptest"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/stretchr/testify/require"
)

// criticalPublicURL is the binary's public_url in these scenarios: AuthKit's
// issuer, the URL DPoP proofs name, and the origin of the links it logs and
// sends.
const criticalPublicURL = "https://billing.critical.invalid"

// operatorRole is a root role short of the owner's: an operator of the
// merchant directory.
const operatorRole = "root:merchant-directory-admin"

// The standalone server's own accounts begin with a setup link the server
// logs, and grow by invitation from the console's Team page.
func TestStaffAccounts(t *testing.T) {
	t.Run("OR-J01-S34/a-fresh-server-logs-one-setup-link-that-creates-the-owner-once", func(t *testing.T) {
		w := newWorld(t)
		keys := staffKeys(t)
		s := startStaffServerWithKeys(t, w, keys)
		links := s.setupLinks()
		require.Len(t, links, 1, "a fresh server logs one setup link: %s", s.log)
		replica := startStaffServerWithKeys(t, w, keys)
		require.Contains(t, replica.log.String(), "no administrator yet: the setup link logged earlier works until it expires; `openrails setup-link` issues a new one")
		require.Empty(t, replica.setupLinks(), "the reminder does not log the live link again")
		token := linkFragment(t, links[0], "/admin/setup", "token")
		groups := s.routeGroups(t)
		for _, group := range []string{"groups", "invitations", "registration", "setup"} {
			require.Contains(t, groups, group, "the console's setup, invitation and Team pages have their routes")
		}

		owner := s.browser(t)
		status, raw := owner.setup(t, token, "owner@critical.invalid", "owner")
		require.Equal(t, http.StatusOK, status, string(raw))
		session, ownerID := owner.enroll(t, raw)
		status, raw = owner.call(t, http.MethodGet, "/auth/v1/groups/root/members", session, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Contains(t, string(raw), ownerID)
		require.Contains(t, string(raw), "root:owner")
		require.True(t, owner.consoleRoot(t, session), "the owner is the console's operator")

		// Spent, the link creates nobody else.
		status, raw = s.browser(t).setup(t, token, "second@critical.invalid", "second")
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.Contains(t, string(raw), "setup_link_invalid")
		status, raw = owner.call(t, http.MethodGet, "/auth/v1/groups/root/members", session, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var members struct{ Data []json.RawMessage }
		require.NoError(t, json.Unmarshal(raw, &members))
		require.Len(t, members.Data, 1, "root holds the owner alone: %s", raw)
		require.Len(t, s.setupLinks(), 1)
	})

	t.Run("OR-J01-S35/setup-link-issues-a-break-glass-owner-link-while-operators-exist", func(t *testing.T) {
		w := newWorld(t)
		keys := staffKeys(t)
		// An init job seeded an operator, so the server announces no link.
		manifest := filepath.Join(t.TempDir(), "bootstrap.yaml")
		require.NoError(t, os.WriteFile(manifest, []byte(`users:
  - email: ops@critical.invalid
    username: seededops
    email_verified: true
    password: { plaintext: "Seeded-operator-1", enforce: true }
    root_role: root:owner
`), 0o600))
		out, err := staffCLI(t, w, keys, nil, "push-auth-bootstrap", "--file", manifest).CombinedOutput()
		require.NoError(t, err, "the operator is seeded: %s", out)
		smtp := map[string]any{"email_smtp": map[string]string{"host": "smtp.critical.invalid", "from": "not an address"}}
		s := startStaffServerWithKeys(t, w, keys, smtp)
		require.Empty(t, s.setupLinks(), "root holds an operator: no link is announced: %s", s.log)
		require.Contains(t, s.log.String(), "email_smtp.from")

		issue := func() string {
			cmd := staffCLI(t, w, keys, smtp, "setup-link")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			require.NoError(t, cmd.Run(), stderr.String())
			require.Contains(t, stderr.String(), "email_smtp.from")
			require.Contains(t, stderr.String(), "single use")
			return linkFragment(t, strings.TrimSpace(stdout.String()), "/admin/setup", "token")
		}
		replaced, token := issue(), issue()
		status, raw := s.browser(t).setup(t, replaced, "replaced@critical.invalid", "replaced")
		require.Equal(t, http.StatusNotFound, status, "a newer link replaces the live one: %s", raw)
		require.Contains(t, string(raw), "setup_link_invalid")

		owner := s.browser(t)
		status, raw = owner.setup(t, token, "breakglass@critical.invalid", "breakglass")
		require.Equal(t, http.StatusOK, status, "the break-glass link works while operators exist: %s", raw)
		session, _ := owner.enroll(t, raw)
		require.True(t, owner.consoleRoot(t, session))
		status, raw = s.browser(t).setup(t, token, "again@critical.invalid", "again")
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.Contains(t, string(raw), "setup_link_invalid")

		// Without the console nothing opens a link: the command refuses.
		out, err = staffCLI(t, w, keys, map[string]any{"admin_console": map[string]any{"disabled": true}}, "setup-link").CombinedOutput()
		require.Error(t, err, string(out))
		require.Contains(t, string(out), "admin_console.disabled")
		require.NotContains(t, string(out), "#token=")
	})

	t.Run("OR-J01-S36/without-email-an-operators-invitation-link-registers-its-invitee-once", func(t *testing.T) {
		// Behind the deployment's proxy, so a second visitor has an address of
		// its own: one address registers once a minute.
		s := startStaffServer(t, newWorld(t), map[string]any{"trusted_proxies": []string{"127.0.0.1/32"}})
		owner, session := s.owner(t)
		// The Team page's invitation by email: none is sent, so its link is
		// the inviter's to hand over.
		const email = "teammate@critical.invalid"
		status, raw := owner.call(t, http.MethodPost, "/auth/v1/groups/root/invitations", session, map[string]string{"email": email, "role": operatorRole})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var created struct {
			Code, URL  string
			Emailed    bool
			Invitation struct{ Role, Email string }
		}
		require.NoError(t, json.Unmarshal(raw, &created))
		require.False(t, created.Emailed, string(raw))
		require.Equal(t, operatorRole, created.Invitation.Role)
		require.Equal(t, email, created.Invitation.Email)
		code := linkFragment(t, created.URL, "/admin/invite", "invite_code")
		require.Equal(t, created.Code, code)

		// The link is the credential: its holder registers at once, the
		// address unproven, and enrolls a second factor, an operator holding
		// the invited role alone.
		invitee := s.browser(t)
		status, raw = invitee.register(t, email, "teammate", code)
		require.Equal(t, http.StatusOK, status, "no code can be sent: the sign-up is answered at once: %s", raw)
		mate, mateID := invitee.enroll(t, raw)
		require.False(t, invitee.emailVerified(t, mate), "nothing proved the address")
		require.True(t, invitee.consoleRoot(t, mate), "the invitee is an operator")
		members := owner.rootMembers(t, session)
		require.Len(t, members, 2, "root holds the owner and the invitee: %v", members)
		require.Equal(t, operatorRole, members[mateID])

		// Spent, the link registers nobody else.
		stranger := s.browser(t)
		stranger.forwardedFor = "203.0.113.7"
		status, raw = stranger.register(t, "stranger@critical.invalid", "stranger", code)
		require.Equal(t, http.StatusNotFound, status, string(raw))
		require.Contains(t, string(raw), "invitation_not_found")
		require.Len(t, owner.rootMembers(t, session), 2)

		// An invite link, for an account that holds one, carries its code
		// as link_code.
		status, raw = owner.call(t, http.MethodPost, "/auth/v1/groups/root/invitations", session, map[string]string{"role": operatorRole})
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &created))
		require.Equal(t, created.Code, linkFragment(t, created.URL, "/admin/invite", "link_code"))
	})

	t.Run("OR-J01-S37/an-emailed-invitation-proves-the-address-and-makes-the-invitee-an-operator", func(t *testing.T) {
		mail := smtptest.Start(t, smtptest.Options{})
		s := startStaffServer(t, newWorld(t), map[string]any{"email_smtp": map[string]any{"host": mail.Host, "port": mail.Port, "from": "ops@critical.invalid"}})
		owner, session := s.owner(t)
		const email = "teammate@critical.invalid"
		status, raw := owner.call(t, http.MethodPost, "/auth/v1/groups/root/invitations", session, map[string]string{"email": email, "role": operatorRole})
		require.Equal(t, http.StatusAccepted, status, "an emailed invitation answers nothing to share: %s", raw)
		// Its code went to the address alone: the invitee reads it there.
		link := regexp.MustCompile(`https://\S+/admin/invite#\S+`).FindString(mailTo(t, mail, email, "invited").Text)
		code := linkFragment(t, link, "/admin/invite", "invite_code")

		// Registering the invited address with it proves the address, so no
		// second code is sent; the invitee enrolls a second factor, an
		// operator from the first request on.
		invitee := s.browser(t)
		status, raw = invitee.register(t, email, "teammate", code)
		require.Equal(t, http.StatusOK, status, string(raw))
		mate, mateID := invitee.enroll(t, raw)
		require.True(t, invitee.emailVerified(t, mate), "the emailed code proved the address")
		for _, m := range mail.Messages() {
			require.False(t, slices.Contains(m.To, email) && strings.Contains(m.Subject, "Verify"), "a second code was sent: %s", m.Subject)
		}
		require.True(t, invitee.consoleRoot(t, mate), "the invitee is an operator")
		require.Equal(t, operatorRole, owner.rootMembers(t, session)[mateID])
	})

	t.Run("OR-J01-S38/a-server-whose-staff-sign-in-elsewhere-advertises-no-groups-or-setup", func(t *testing.T) {
		// A hosted product whose staff sign in elsewhere mounts sign-in alone:
		// nothing offers the first owner's setup, invitations or a Team.
		elsewhere := newStandaloneWorld(t, func(c map[string]any) { c["Console"], c["StaffElsewhere"] = true, true })
		groups := fixtureRouteGroups(t, elsewhere)
		for _, group := range []string{"groups", "invitations", "setup"} {
			require.NotContains(t, groups, group)
		}
		status, raw := elsewhere.request(t, http.MethodPost, "/auth/v1/setup", "", map[string]string{"token": "x"})
		require.Equal(t, http.StatusNotFound, status, string(raw))
		status, raw = elsewhere.request(t, http.MethodGet, "/auth/v1/groups/root/members", elsewhere.AliceToken, nil)
		require.Equal(t, http.StatusNotFound, status, string(raw))

		// Without the console no page opens a setup link, so none is mounted;
		// the server's own accounts still have their groups.
		headless := newStandaloneWorld(t)
		groups = fixtureRouteGroups(t, headless)
		require.Contains(t, groups, "groups")
		require.NotContains(t, groups, "setup")
	})

	t.Run("OR-J01-S39/a-root-operator-creates-a-merchant-from-the-console-and-owns-it", func(t *testing.T) {
		s := startStaffServer(t, newWorld(t), vaultOverlay(t))
		owner, session := s.owner(t)
		ownerID := owner.userID(t, session)
		before := owner.consoleMerchants(t, session)

		// The console's New merchant, as its page sends it.
		status, raw := owner.call(t, http.MethodPost, "/admin/merchants", session, map[string]string{"name": "acme-shop", "display_name": "Acme Shop"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var created consoleMerchant
		require.NoError(t, json.Unmarshal(raw, &created))
		require.Equal(t, "acme-shop", created.Slug)
		require.Equal(t, "live", created.Environment)
		require.NotNil(t, created.PairedMerchantID, "creating a live merchant automatically provisions and pairs its test book")
		require.Equal(t, "Acme Shop", created.DisplayName, "Vault holds configuration: the display name is written")
		require.Equal(t, "owner", created.Role)
		require.Equal(t, "merchant:owner", owner.groupMembers(t, session, created.ID)[ownerID], "the operator who created it owns its team")
		require.Equal(t, "merchant:owner", owner.groupMembers(t, session, *created.PairedMerchantID)[ownerID], "the operator also owns the paired test book")
		after := owner.consoleMerchants(t, session)
		require.Len(t, after, len(before)+2)
		require.Contains(t, after, created.ID)
		require.Equal(t, "Acme Shop", after[created.ID].DisplayName)
		require.Contains(t, after, *created.PairedMerchantID)
		paired := after[*created.PairedMerchantID]
		require.Equal(t, "acme-shop", paired.Slug)
		require.Equal(t, "test", paired.Environment)
		require.NotNil(t, paired.PairedMerchantID)
		require.Equal(t, created.ID, *paired.PairedMerchantID)
		require.Equal(t, "Acme Shop", paired.DisplayName)

		// A name held, a malformed one and an unknown field create nothing.
		for _, refused := range []struct {
			body   map[string]string
			status int
			code   string
		}{
			{map[string]string{"name": "acme-shop"}, http.StatusConflict, "resource_conflict"},
			{map[string]string{"name": "Not A Name"}, http.StatusBadRequest, "invalid_param"},
			{map[string]string{"name": "other-shop", "owner": ownerID}, http.StatusBadRequest, "unknown_field"},
		} {
			status, raw = owner.call(t, http.MethodPost, "/admin/merchants", session, refused.body)
			require.Equal(t, refused.status, status, string(raw))
			require.Contains(t, string(raw), refused.code)
		}
		require.Len(t, owner.consoleMerchants(t, session), len(after))
	})

	t.Run("OR-J01-S40/only-a-root-operator-holding-the-create-permission-creates-a-merchant", func(t *testing.T) {
		// Behind the deployment's proxy, so the second invitee registers
		// from an address of its own.
		s := startStaffServer(t, newWorld(t), map[string]any{"trusted_proxies": []string{"127.0.0.1/32"}})
		owner, session := s.owner(t)
		status, raw := owner.call(t, http.MethodPost, "/admin/merchants", session, map[string]string{"name": "team-shop"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		var shop consoleMerchant
		require.NoError(t, json.Unmarshal(raw, &shop))
		count := len(owner.consoleMerchants(t, session))

		// The merchant's staff, who are no root operators.
		staff := s.invitee(t, owner, session, shop.ID, "merchant:support", "shopsupport@critical.invalid", "shopsupport", "")
		// An operator of the directory who reads it alone.
		viewer := s.invitee(t, owner, session, "root", "root:merchant-directory-viewer", "dirviewer@critical.invalid", "dirviewer", "203.0.113.7")
		for name, caller := range map[string]staffSession{"the merchant's staff": staff, "an operator without root:merchants:create": viewer} {
			status, raw = caller.b.call(t, http.MethodPost, "/admin/merchants", caller.session, map[string]string{"name": "refused-shop"})
			require.Equal(t, http.StatusForbidden, status, "%s: %s", name, raw)
			require.Contains(t, string(raw), "permission_required")
		}
		require.True(t, viewer.b.consoleRoot(t, viewer.session), "the viewer is a root operator")
		require.Contains(t, staff.b.consoleMerchants(t, staff.session), shop.ID, "the staff member reaches the merchant")

		// No credential is refused; a file holds configuration, so a display
		// name is refused before anything is created.
		status, raw = s.browser(t).call(t, http.MethodPost, "/admin/merchants", "", map[string]string{"name": "refused-shop"})
		require.Equal(t, http.StatusUnauthorized, status, string(raw))
		status, raw = owner.call(t, http.MethodPost, "/admin/merchants", session, map[string]string{"name": "refused-shop", "display_name": "Refused"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), "merchant_config_read_only")
		require.Len(t, owner.consoleMerchants(t, session), count, "nothing refused was created")
	})
}

// staffServer is the openrails binary serving a world's database.
type staffServer struct {
	base string
	log  *lockedBuffer
}

// staffKeys is a directory holding AuthKit's signing key and totp.key.
func staffKeys(t *testing.T) string {
	t.Helper()
	keys := t.TempDir()
	writeSigningKeys(t, keys)
	writeTOTPKey(t, keys)
	return keys
}

// staffCLI is an openrails command on w's database and keys, its
// configuration extended by extra.
func staffCLI(t *testing.T, w *world, keys string, extra map[string]any, args ...string) *exec.Cmd {
	t.Helper()
	settings := map[string]any{"public_url": criticalPublicURL, "auth": map[string]any{"keys": map[string]any{"path": keys}}}
	for key, value := range extra {
		settings[key] = value
	}
	return hostCLICommand(t, w, settings, args...)
}

func startStaffServer(t *testing.T, w *world, extra ...map[string]any) *staffServer {
	t.Helper()
	return startStaffServerWithKeys(t, w, staffKeys(t), extra...)
}

// startStaffServerWithKeys runs run-server and waits until its background
// work, AuthKit's included, runs.
func startStaffServerWithKeys(t *testing.T, w *world, keys string, extra ...map[string]any) *staffServer {
	t.Helper()
	base, log, _ := runServer(t, w, keys, extra...)
	eventually(t, func() bool { return strings.Contains(log.String(), "OpenRails background work running") }, 90*time.Second, 200*time.Millisecond, "the server starts its background work: %s", log)
	return &staffServer{base: base, log: log}
}

// setupLinks are the first owner's setup links the server logged.
func (s *staffServer) setupLinks() []string {
	var out []string
	for line := range strings.SplitSeq(s.log.String(), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		msg, _ := record["msg"].(string)
		link, _ := record["url"].(string)
		if strings.Contains(msg, "no administrator yet") && link != "" {
			out = append(out, link)
		}
	}
	return out
}

// routeGroups are the AuthKit route groups the server advertises.
func (s *staffServer) routeGroups(t *testing.T) []string {
	t.Helper()
	status, raw := s.browser(t).call(t, http.MethodGet, "/auth/v1/capabilities", "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var caps struct {
		RouteGroups []string `json:"route_groups"`
	}
	require.NoError(t, json.Unmarshal(raw, &caps))
	return caps.RouteGroups
}

func fixtureRouteGroups(t *testing.T, w *standaloneWorld) []string {
	t.Helper()
	status, raw := w.request(t, http.MethodGet, "/auth/v1/capabilities", "", nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var caps struct {
		RouteGroups []string `json:"route_groups"`
	}
	require.NoError(t, json.Unmarshal(raw, &caps))
	require.NotEmpty(t, caps.RouteGroups, string(raw))
	return caps.RouteGroups
}

// owner creates the owner with the link the server logged and signs them in.
func (s *staffServer) owner(t *testing.T) (*staffBrowser, string) {
	t.Helper()
	links := s.setupLinks()
	require.Len(t, links, 1, "a fresh server logs one setup link: %s", s.log)
	b := s.browser(t)
	status, raw := b.setup(t, linkFragment(t, links[0], "/admin/setup", "token"), "owner@critical.invalid", "owner")
	require.Equal(t, http.StatusOK, status, string(raw))
	session, _ := b.enroll(t, raw)
	return b, session
}

// staffBrowser is a person's browser at the server: one DPoP key, which
// every sign-in binds its session to, and the address the deployment's
// proxy forwards for it ("" for none).
type staffBrowser struct {
	s            *staffServer
	key          *authtest.DPoPKey
	forwardedFor string
}

func (s *staffServer) browser(t *testing.T) *staffBrowser {
	return &staffBrowser{s: s, key: authtest.NewDPoPKey(t)}
}

// call sends body to path with a fresh proof of the key, bound to token when
// one is given, and once more with the server's DPoP nonce when it asks.
func (b *staffBrowser) call(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		require.NoError(t, err)
	}
	nonce := ""
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(t.Context(), method, b.s.base+path, bytes.NewReader(payload))
		require.NoError(t, err)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if b.forwardedFor != "" {
			req.Header.Set("X-Forwarded-For", b.forwardedFor)
		}
		// A proof names the URL clients reach: the public one.
		target, _, _ := strings.Cut(path, "?")
		req.Header.Set("DPoP", b.key.Proof(t, method, criticalPublicURL+target, token, nonce))
		if token != "" {
			req.Header.Set("Authorization", "DPoP "+token)
		}
		response, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		if next := response.Header.Get("DPoP-Nonce"); attempt == 0 && response.StatusCode == http.StatusUnauthorized && next != "" {
			nonce = next
			continue
		}
		return response.StatusCode, raw
	}
}

// setup spends a setup link's token on an owner account, as the console's
// /admin/setup page does.
func (b *staffBrowser) setup(t *testing.T, token, email, username string) (int, []byte) {
	t.Helper()
	return b.call(t, http.MethodPost, "/auth/v1/setup", "", map[string]string{"token": token, "email": email, "username": username, "password": authtest.Password})
}

// register signs up with an invitation's code, as the console's
// /admin/invite page does.
func (b *staffBrowser) register(t *testing.T, email, username, code string) (int, []byte) {
	t.Helper()
	return b.call(t, http.MethodPost, "/auth/v1/register", "", map[string]string{"identifier": email, "username": username, "password": authtest.Password, "invite_code": code})
}

// emailVerified reports whether the session's account has proved its email.
func (b *staffBrowser) emailVerified(t *testing.T, session string) bool {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/auth/v1/me", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var me struct {
		EmailVerified bool `json:"email_verified"`
	}
	require.NoError(t, json.Unmarshal(raw, &me))
	return me.EmailVerified
}

// rootMembers are root's people, each account id with its role.
func (b *staffBrowser) rootMembers(t *testing.T, session string) map[string]string {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/auth/v1/groups/root/members", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page struct {
		Data []struct {
			Subject struct{ ID string }
			Role    string
		}
	}
	require.NoError(t, json.Unmarshal(raw, &page))
	out := make(map[string]string, len(page.Data))
	for _, m := range page.Data {
		out[m.Subject.ID] = m.Role
	}
	return out
}

// enroll finishes a first sign-in, which the server's accounts start by
// enrolling a second factor: an authenticator app. It returns the session's
// access token and the account's id.
func (b *staffBrowser) enroll(t *testing.T, signIn []byte) (string, string) {
	t.Helper()
	var first struct {
		Status     string
		Enrollment struct {
			TokenSet struct {
				AccessToken string `json:"access_token"`
			} `json:"token_set"`
		}
	}
	require.NoError(t, json.Unmarshal(signIn, &first))
	require.Equal(t, "enrollment_required", first.Status, "a first sign-in enrolls a second factor: %s", signIn)
	enrollment := first.Enrollment.TokenSet.AccessToken
	status, raw := b.call(t, http.MethodPost, "/auth/v1/me/2fa/setup", enrollment, map[string]string{"method": "totp"})
	require.Equal(t, http.StatusOK, status, string(raw))
	var totp struct{ Secret string }
	require.NoError(t, json.Unmarshal(raw, &totp))
	status, raw = b.call(t, http.MethodPost, "/auth/v1/me/2fa/factors", enrollment, map[string]string{"method": "totp", "code": authtest.TOTPCode(t, totp.Secret, time.Now())})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var created struct {
		Auth struct {
			Status   string
			TokenSet struct {
				AccessToken string `json:"access_token"`
			} `json:"token_set"`
			User struct{ ID string }
		}
	}
	require.NoError(t, json.Unmarshal(raw, &created))
	require.Equal(t, "complete", created.Auth.Status, string(raw))
	require.NotEmpty(t, created.Auth.TokenSet.AccessToken, string(raw))
	return created.Auth.TokenSet.AccessToken, created.Auth.User.ID
}

// consoleRoot reports whether the console's merchant directory reads the
// session as a root operator's.
func (b *staffBrowser) consoleRoot(t *testing.T, session string) bool {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/admin/merchants", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page struct{ Root bool }
	require.NoError(t, json.Unmarshal(raw, &page))
	return page.Root
}

// linkFragment is the fragment parameter name of link, a console page at
// path beneath the public URL; the code never reaches a server.
func linkFragment(t *testing.T, link, path, name string) string {
	t.Helper()
	u, err := url.Parse(link)
	require.NoError(t, err, link)
	require.Equal(t, criticalPublicURL+path, u.Scheme+"://"+u.Host+u.Path, link)
	require.Empty(t, u.RawQuery, link)
	q, err := url.ParseQuery(u.Fragment)
	require.NoError(t, err, link)
	require.NotEmpty(t, q.Get(name), "%s carries no %s", link, name)
	return q.Get(name)
}

// mailTo is the newest message to address whose subject names about.
func mailTo(t *testing.T, mail *smtptest.Server, address, about string) smtptest.Message {
	t.Helper()
	var found smtptest.Message
	eventually(t, func() bool {
		for _, m := range slices.Backward(mail.Messages()) {
			if slices.Contains(m.To, address) && strings.Contains(m.Subject, about) {
				found = m
				return true
			}
		}
		return false
	}, 30*time.Second, 100*time.Millisecond, "a message to %s about %q", address, about)
	return found
}

// vaultOverlay is configuration in a fresh KV mount of the critical Vault.
func vaultOverlay(t *testing.T) map[string]any {
	t.Helper()
	addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
	require.NotEmpty(t, addr, "critical configuration cases require real Vault")
	require.NotEmpty(t, token)
	t.Setenv(vaulttest.AddrEnv, addr)
	t.Setenv(vaulttest.TokenEnv, token)
	vault := vaulttest.New(t)
	return map[string]any{"vault": map[string]any{"address": addr, "token": token, "kv_mount": vault.Config().KVMount}}
}

// consoleMerchant is a merchant as the console's directory and New merchant
// answer it.
type consoleMerchant struct {
	ID               string  `json:"id"`
	Slug             string  `json:"slug"`
	Environment      string  `json:"environment"`
	PairedMerchantID *string `json:"paired_merchant_id"`
	DisplayName      string  `json:"display_name"`
	Role             string  `json:"role"`
}

// consoleMerchants are the merchants the console's directory lists for the
// session, by id.
func (b *staffBrowser) consoleMerchants(t *testing.T, session string) map[string]consoleMerchant {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/admin/merchants", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page struct{ Data []consoleMerchant }
	require.NoError(t, json.Unmarshal(raw, &page))
	out := make(map[string]consoleMerchant, len(page.Data))
	for _, m := range page.Data {
		out[m.ID] = m
	}
	return out
}

// userID is the session's account id.
func (b *staffBrowser) userID(t *testing.T, session string) string {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/auth/v1/me", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var me struct{ ID string }
	require.NoError(t, json.Unmarshal(raw, &me))
	require.NotEmpty(t, me.ID, string(raw))
	return me.ID
}

// groupMembers are a group's people, each account id with its role.
func (b *staffBrowser) groupMembers(t *testing.T, session, group string) map[string]string {
	t.Helper()
	status, raw := b.call(t, http.MethodGet, "/auth/v1/groups/"+group+"/members", session, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page struct {
		Data []struct {
			Subject struct{ ID string }
			Role    string
		}
	}
	require.NoError(t, json.Unmarshal(raw, &page))
	out := make(map[string]string, len(page.Data))
	for _, m := range page.Data {
		out[m.Subject.ID] = m.Role
	}
	return out
}

// staffSession is a signed-in person: their browser and session.
type staffSession struct {
	b       *staffBrowser
	session string
}

// invitee is a person the owner invites into group with role, registered
// through the invitation's link from forwardedFor ("" for none) and signed
// in.
func (s *staffServer) invitee(t *testing.T, owner *staffBrowser, session, group, role, email, username, forwardedFor string) staffSession {
	t.Helper()
	status, raw := owner.call(t, http.MethodPost, "/auth/v1/groups/"+group+"/invitations", session, map[string]string{"email": email, "role": role})
	require.Equal(t, http.StatusCreated, status, string(raw))
	var created struct{ Code string }
	require.NoError(t, json.Unmarshal(raw, &created))
	b := s.browser(t)
	b.forwardedFor = forwardedFor
	status, raw = b.register(t, email, username, created.Code)
	require.Equal(t, http.StatusOK, status, string(raw))
	signedIn, _ := b.enroll(t, raw)
	return staffSession{b, signedIn}
}
