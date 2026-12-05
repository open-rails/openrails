package config

import (
	"strings"
	"testing"
)

func TestValidateSolanaRPCURL(t *testing.T) {
	const secretToken = "super-secret-helius-token-xyz"
	for _, c := range []struct {
		name string
		env  string
		raw  string
		want string
	}{
		{"mainnet public https", "mainnet", "https://mainnet.helius-rpc.com/?api-key=" + secretToken, ""},
		{"mainnet metadata IP blocked", "mainnet", "https://169.254.169.254/?api-key=" + secretToken, "not publicly routable"},
		{"mainnet private IP blocked", "mainnet", "https://10.0.0.5/rpc/" + secretToken, "not publicly routable"},
		{"mainnet loopback IP blocked", "mainnet", "https://127.0.0.1:8899/" + secretToken, "not publicly routable"},
		{"mainnet localhost blocked", "mainnet", "https://localhost:8899/" + secretToken, "not publicly routable"},
		{"mainnet http loopback blocked", "mainnet", "http://127.0.0.1:8899/" + secretToken, "must be https"},
		{"mainnet http public blocked", "mainnet", "http://mainnet.helius-rpc.com/" + secretToken, "must be https"},
		{"devnet public https", "devnet", "https://api.devnet.solana.com", ""},
		{"devnet loopback http allowed", "devnet", "http://127.0.0.1:8899/merchant", ""},
		{"devnet loopback https allowed", "devnet", "https://127.0.0.1:8899/merchant", ""},
		{"testnet loopback http allowed", "testnet", "http://127.0.0.1:8899/merchant", ""},
		{"devnet metadata IP blocked", "devnet", "https://169.254.169.254/rpc/" + secretToken, "not publicly routable"},
		{"devnet private IP blocked", "devnet", "https://10.0.0.5/rpc/" + secretToken, "not publicly routable"},
		{"devnet private http blocked", "devnet", "http://10.0.0.5:8899/" + secretToken, "must be https"},
		{"devnet public http blocked", "devnet", "http://api.devnet.solana.com", "must be https"},
		{"not absolute url", "mainnet", "/relative/" + secretToken, "not an absolute URL"},
	} {
		err := ValidateSolanaRPCURL(c.env, c.raw)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected error %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want substring %q", c.name, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), secretToken) {
			t.Errorf("%s: error leaked rpc_url secret: %v", c.name, err)
		}
	}
}
