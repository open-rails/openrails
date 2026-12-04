package nmi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/gen"
)

// bookDB answers GetBookTag with one book.
type bookDB struct {
	gen.DBTX
	id uuid.UUID
}

func (b bookDB) QueryRow(context.Context, string, ...any) pgx.Row { return b }

func (b bookDB) Scan(dest ...any) error {
	*dest[0].(*uuid.UUID), *dest[1].(*time.Time) = b.id, time.Now()
	return nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Every buffer that held a card is zero once the call returns, the book tag
// appended to it included.
func TestCardBuffersAreWipedWithTheBookTag(t *testing.T) {
	merchantID, book := uuid.New(), uuid.New()
	booktag.Register(merchantID, booktag.NewSource(gen.New(bookDB{id: book})))
	var wire []string
	var bodies []func() (io.ReadCloser, error)
	client := &NMIClient{accountMerchantID: merchantID, SecurityKey: "key", DirectPostURL: "http://127.0.0.1:9/api/transact.php", LoopbackFixture: true, Log: slog.Default(),
		httpClient: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			wire, bodies = append(wire, string(raw)), append(bodies, r.GetBody)
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("response=1&response_code=100&customer_vault_id=vault"))}, nil
		})}}
	card, err := cardguard.NewCard("4111111111111111", 12, 2030, "789")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateCustomerVaultFromCard(t.Context(), "vault", "billing", CreateCustomerVaultData{FirstName: "Ada"}, card); err != nil {
		t.Fatal(err)
	}
	// A caller's body with no room for the tag: the grown copy is wiped too.
	body := []byte("customer_vault=add_customer&ccnumber=4111111111111111&ccexp=1230&cvv=789")
	if _, err := client.sendDirectBody(t.Context(), "add_customer", body[:len(body):len(body)]); err != nil {
		t.Fatal(err)
	}
	clear(body)
	if len(wire) != 2 {
		t.Fatalf("requests: %d", len(wire))
	}
	for i, sent := range wire {
		if !strings.Contains(sent, "4111111111111111") || !strings.Contains(sent, booktag.NMIField+"="+book.String()) {
			t.Fatalf("request %d sent no card or no book tag: %q", i, sent)
		}
		r, err := bodies[i]()
		if err != nil {
			t.Fatal(err)
		}
		after, _ := io.ReadAll(r)
		if strings.Trim(string(after), "\x00") != "" {
			t.Fatalf("request %d: the buffer that held the card still holds %q", i, after)
		}
	}
}
