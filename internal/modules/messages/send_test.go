package messages

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"testing"
)

// TestOnlyARecipientRefusalIsFinal reads errors as helpers/smtp words them.
func TestOnlyARecipientRefusalIsFinal(t *testing.T) {
	reply := func(code int) error { return &textproto.Error{Code: code, Msg: "refused"} }
	for _, c := range []struct {
		err  error
		want refusal
		step string
	}{
		{fmt.Errorf("smtp: RCPT TO: %w", reply(550)), recipientRefused, ""},
		{fmt.Errorf("deliver: %w", fmt.Errorf("smtp: RCPT TO: %w", reply(553))), recipientRefused, ""},
		{fmt.Errorf("smtp: RCPT TO: %w", reply(450)), retryable, ""},
		{fmt.Errorf("smtp: MAIL FROM: %w", reply(550)), senderRefused, "MAIL FROM"},
		{fmt.Errorf("smtp: AUTH: %w", reply(535)), senderRefused, "AUTH"},
		{fmt.Errorf("smtp: AUTH: %w", reply(454)), outage, ""},
		{fmt.Errorf("smtp: MAIL FROM: %w", reply(450)), outage, ""},
		{fmt.Errorf("smtp: greeting: %w", reply(421)), outage, ""},
		{fmt.Errorf("smtp: EHLO: %w", reply(450)), outage, ""},
		{fmt.Errorf("smtp: STARTTLS: %w", reply(454)), outage, ""},
		{fmt.Errorf("smtp: DATA: %w", reply(451)), retryable, ""},
		{fmt.Errorf("smtp: greeting: %w", reply(554)), retryable, ""},
		{fmt.Errorf("smtp: DATA: %w", reply(552)), senderRefused, "DATA"},
		{fmt.Errorf("smtp: DATA: %w", &textproto.Error{Code: 554, Msg: "5.7.1 rejected"}), senderRefused, "DATA"},
		{errors.New("smtp: no from address: set the merchant's profile from_email or the sender's From"), senderRefused, "From"},
		{fmt.Errorf("smtp: EHLO: %w", reply(500)), retryable, ""},
		{fmt.Errorf("smtp: %w", context.DeadlineExceeded), outage, ""},
		{fmt.Errorf("smtp: dial: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}), outage, ""},
		{fmt.Errorf("smtp: RCPT TO: %w", &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}), outage, ""},
		{fmt.Errorf("smtp: %w", io.EOF), retryable, ""},
		{fmt.Errorf("smtp: %w", context.Canceled), retryable, ""},
		{&net.OpError{Op: "read", Net: "tcp", Err: context.Canceled}, retryable, ""},
		{fmt.Errorf("smtp: RCPT TO: %w (%w)", reply(450), context.DeadlineExceeded), retryable, ""},
		{fmt.Errorf("smtp: DATA: %w (%w)", reply(451), &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}), retryable, ""},
		{errors.New("a host's sender failed"), retryable, ""},
	} {
		if got, step, _ := refusalOf(c.err); got != c.want || step != c.step {
			t.Errorf("%v: (%v, %q), want (%v, %q)", c.err, got, step, c.want, c.step)
		}
	}
}
