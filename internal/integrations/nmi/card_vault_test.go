package nmi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/open-rails/openrails/internal/booktag"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/db/gen"
)

type staticBookTagDB struct {
	bookID    uuid.UUID
	startedAt time.Time
}

func (staticBookTagDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("unexpected Exec")
}

func (staticBookTagDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (d staticBookTagDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return d
}

func (d staticBookTagDB) Scan(dest ...any) error {
	*(dest[0].(*uuid.UUID)) = d.bookID
	*(dest[1].(*time.Time)) = d.startedAt
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func registerTestBookTag(merchantID, bookID uuid.UUID) {
	booktag.Register(merchantID, booktag.NewSource(gen.New(staticBookTagDB{
		bookID:    bookID,
		startedAt: time.Unix(1700000000, 0).UTC(),
	})))
}

func assertAllZero(t *testing.T, buf []byte) {
	t.Helper()
	if len(buf) == 0 {
		t.Fatal("expected non-empty captured buffer")
	}
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("buffer byte %d was not zeroed (0x%02x)", i, b)
		}
	}
}

func TestSendDirectBodyWipesGrownBookTagBuffer(t *testing.T) {
	merchantID := uuid.New()
	bookID := uuid.New()
	registerTestBookTag(merchantID, bookID)

	var sent string
	var getBody func() (io.ReadCloser, error)
	client := &NMIClient{
		accountMerchantID: merchantID,
		SecurityKey:       "test-key",
		DirectPostURL:     "http://127.0.0.1:9/api/transact.php",
		LoopbackFixture:   true,
		Log:               slog.Default(),
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				getBody = r.GetBody
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				sent = string(raw)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("response=1&response_code=100&customer_vault_id=v_1")),
				}, nil
			}),
		},
	}

	// Tight slice (cap == len) forces tagged() to allocate a new backing array.
	payload := "customer_vault=add_customer&ccnumber=4111111111111111&ccexp=1230&cvv=789"
	body := make([]byte, len(payload))
	copy(body, payload)

	if _, err := client.sendDirectBody(context.Background(), "add_customer", body); err != nil {
		t.Fatalf("sendDirectBody: %v", err)
	}
	if !strings.Contains(sent, "4111111111111111") || !strings.Contains(sent, booktag.NMIField+"="+bookID.String()) {
		t.Fatalf("wire body missing card or booktag: %q", sent)
	}
	if getBody == nil {
		t.Fatal("expected request GetBody to capture backing bytes.Reader")
	}
	rc, err := getBody()
	if err != nil {
		t.Fatalf("GetBody: %v", err)
	}
	after, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll after return: %v", err)
	}
	assertAllZero(t, after)
}

func TestCreateCustomerVaultFromCardWipesBufferWithBookTag(t *testing.T) {
	merchantID := uuid.New()
	bookID := uuid.New()
	registerTestBookTag(merchantID, bookID)

	card, err := cardguard.NewCard("4111111111111111", 12, 2030, "789")
	if err != nil {
		t.Fatalf("NewCard: %v", err)
	}

	var sent string
	var getBody func() (io.ReadCloser, error)
	client := &NMIClient{
		accountMerchantID: merchantID,
		SecurityKey:       "test-key",
		DirectPostURL:     "http://127.0.0.1:9/api/transact.php",
		LoopbackFixture:   true,
		Log:               slog.Default(),
		httpClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				getBody = r.GetBody
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					return nil, err
				}
				sent = string(raw)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("response=1&response_code=100&customer_vault_id=vault_1")),
				}, nil
			}),
		},
	}

	resp, err := client.CreateCustomerVaultFromCard(context.Background(), "vault_1", "bill_1", CreateCustomerVaultData{
		FirstName: "Ada",
		LastName:  "Lovelace",
	}, card)
	if err != nil {
		t.Fatalf("CreateCustomerVaultFromCard: %v", err)
	}
	if resp.CustomerVaultID != "vault_1" {
		t.Fatalf("CustomerVaultID = %q, want vault_1", resp.CustomerVaultID)
	}
	if !strings.Contains(sent, "ccnumber=4111111111111111") || !strings.Contains(sent, "cvv=789") || !strings.Contains(sent, booktag.NMIField+"="+bookID.String()) {
		t.Fatalf("wire body missing card fields or booktag: %q", sent)
	}
	rc, err := getBody()
	if err != nil {
		t.Fatalf("GetBody: %v", err)
	}
	after, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatalf("ReadAll after return: %v", err)
	}
	assertAllZero(t, after)

	// Confirm tagged() did not need to reallocate when bookTagCap was reserved.
	prealloc := make([]byte, 0, len("customer_vault=add_customer")+cardFieldsCap+bookTagCap)
	prealloc = append(prealloc, "customer_vault=add_customer&ccnumber=4111111111111111&ccexp=1230&cvv=789"...)
	out, grew := client.tagged(context.Background(), "add_customer", prealloc)
	if grew {
		t.Fatal("expected preallocated card buffer to fit booktag without reallocating")
	}
	if !bytes.Contains(out, []byte(booktag.NMIField+"="+bookID.String())) {
		t.Fatalf("tagged output missing booktag: %q", out)
	}
	clear(out[:cap(out)])
}
