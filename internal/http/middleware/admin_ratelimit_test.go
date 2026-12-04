package middleware

import "testing"

// Two issuers never share a lockout key, and each key parses back to itself.
func TestAdminActorKey(t *testing.T) {
	a := adminActorKey("https://t.auth0.com/|auth0", "123")
	b := adminActorKey("https://t.auth0.com/", "auth0|123")
	if a == b {
		t.Fatalf("two issuers' subjects share the key %q", a)
	}
	for _, key := range []string{a, b, adminActorKey("https://issuer.example/%7C", "50%")} {
		if parsed, err := parseAdminActor(key); err != nil || parsed != key {
			t.Fatalf("%q parses to %q, %v", key, parsed, err)
		}
	}
	if _, err := parseAdminActor("https://t.auth0.com/|auth0|123"); err == nil {
		t.Fatal("an unescaped | inside a part is ambiguous")
	}
}
