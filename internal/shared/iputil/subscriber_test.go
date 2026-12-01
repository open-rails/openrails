package iputil

import "testing"

func TestSubscriber(t *testing.T) {
	for in, want := range map[string]string{
		"2001:db8:1:2:aaaa::1":    "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ee::9": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":         "2001:db8:1:3::/64",
		"fe80::1%eth0":            "fe80::/64",
		"203.0.113.7":             "203.0.113.7",
		"::ffff:203.0.113.7":      "::ffff:203.0.113.7",
		"not an address":          "not an address",
	} {
		if got := Subscriber(in); got != want {
			t.Errorf("Subscriber(%q) = %q, want %q", in, got, want)
		}
	}
}
