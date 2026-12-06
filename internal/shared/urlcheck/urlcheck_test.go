package urlcheck

import "testing"

func TestValidatePublicURL(t *testing.T) {
	tests := []struct {
		name          string
		raw           string
		allowLoopback bool
		originOnly    bool
		wantErr       bool
	}{
		{name: "https origin", raw: "https://api.example.com", allowLoopback: false, originOnly: true},
		{name: "https path allowed", raw: "https://api.example.com/v1", allowLoopback: false, originOnly: false},
		{name: "https path refused for originOnly", raw: "https://api.example.com/v1", allowLoopback: false, originOnly: true, wantErr: true},
		{name: "http localhost allowed", raw: "http://localhost:8080", allowLoopback: true, originOnly: true},
		{name: "http ipv4 loopback allowed", raw: "http://127.0.0.1:8080/billing", allowLoopback: true, originOnly: false},
		{name: "http ipv6 loopback allowed", raw: "http://[::1]:8080", allowLoopback: true, originOnly: true},
		{name: "http localhost refused without opt-in", raw: "http://localhost:8080", allowLoopback: false, originOnly: true, wantErr: true},
		{name: "http non-loopback refused", raw: "http://api.example.com", allowLoopback: true, originOnly: false, wantErr: true},
		{name: "credentials refused", raw: "https://user:pass@api.example.com", allowLoopback: true, originOnly: false, wantErr: true},
		{name: "query refused", raw: "https://api.example.com?a=1", allowLoopback: true, originOnly: false, wantErr: true},
		{name: "fragment refused", raw: "https://api.example.com#frag", allowLoopback: true, originOnly: false, wantErr: true},
		{name: "relative refused", raw: "/v1/foo", allowLoopback: true, originOnly: false, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePublicURL(tc.raw, tc.allowLoopback, tc.originOnly)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidatePublicURL(%q, %v, %v) = nil, want error", tc.raw, tc.allowLoopback, tc.originOnly)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidatePublicURL(%q, %v, %v) unexpected error: %v", tc.raw, tc.allowLoopback, tc.originOnly, err)
			}
		})
	}
}
