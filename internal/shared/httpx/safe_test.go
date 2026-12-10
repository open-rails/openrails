package httpx

import (
	"net"
	"testing"
	"time"
)

func TestPolicyClientWithTransportReusesTransport(t *testing.T) {
	policy := Policy{Allow: func(ip net.IP) bool { return ip.IsLoopback() }}
	tr := policy.Transport(5 * time.Second)
	if tr == nil || tr.DialContext == nil || !tr.ForceAttemptHTTP2 {
		t.Fatalf("Transport() returned invalid transport: %+v", tr)
	}

	c1 := policy.ClientWithTransport(2*time.Second, tr)
	c2 := policy.ClientWithTransport(9*time.Second, tr)
	if c1.Transport != tr || c2.Transport != tr {
		t.Fatalf("ClientWithTransport did not reuse supplied transport: %p vs %p vs %p", c1.Transport, c2.Transport, tr)
	}
	if c1.Timeout != 2*time.Second || c2.Timeout != 9*time.Second {
		t.Fatalf("per-client timeouts not preserved: %s, %s", c1.Timeout, c2.Timeout)
	}
	if c1.CheckRedirect == nil || c2.CheckRedirect == nil {
		t.Fatal("CheckRedirect must be wired on ClientWithTransport")
	}
}
