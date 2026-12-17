package invoices

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
)

// RequestFacts are what a checkout's request tells of its customer: the
// country a Cloudflare proxy reported and the preferred language, both only
// for the customer in person, and the merchant's attribution.
type RequestFacts struct {
	IPCountry   string
	Language    string
	Brand       string
	Attribution billing.Attribution
}

const (
	maxAttribution = 100
	// maxRawAttribution bounds a value before it is decoded and normalized.
	maxRawAttribution = 4096
)

var (
	countryShape  = regexp.MustCompile(`^[A-Z]{2}$`)
	languageShape = regexp.MustCompile(`^[a-z]{2,3}(-([A-Z]{2}|[0-9]{3}))?$`)
	hostShape     = regexp.MustCompile(`^[a-z0-9_]([a-z0-9_.-]{0,251}[a-z0-9_])?$`)
	escape        = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	// cardJoints are separators a card number may be written with beyond
	// the spaces and dashes cardguard reads.
	cardJoints = strings.NewReplacer(".", " ", "/", " ", "_", " ")
)

// Country is s as an ISO 3166-1 alpha-2 code, or "".
func Country(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	if !countryShape.MatchString(s) {
		return ""
	}
	return s
}

// language is s when it is a language[-region] tag, else "".
func language(s string) string {
	if !languageShape.MatchString(s) {
		return ""
	}
	return s
}

// AttributionDrop is an attribution field left out of a checkout, and why:
// too_long, unprintable, personal_data (an email address or card number) or
// not_a_host.
type AttributionDrop struct {
	Field  string
	Reason string
}

// CheckAttribution is what of a is kept on a checkout: each field
// percent-decoded, NFKC-normalized and trimmed, the referrer reduced to its
// lowercase ASCII host. A field that is blank is absent; one that is too
// long, unprintable, or carries an email address or a card number is left
// out and reported in drops. Attribution never refuses a sale.
func CheckAttribution(a *billing.Attribution) (kept billing.Attribution, drops []AttributionDrop) {
	if a == nil {
		return billing.Attribution{}, nil
	}
	for _, f := range []struct {
		name string
		in   *string
		out  **string
	}{{"source", a.Source, &kept.Source}, {"medium", a.Medium, &kept.Medium}, {"campaign", a.Campaign, &kept.Campaign},
		{"term", a.Term, &kept.Term}, {"content", a.Content, &kept.Content}, {"affiliate", a.Affiliate, &kept.Affiliate}} {
		v, reason := attributionText(f.in)
		if reason != "" {
			drops = append(drops, AttributionDrop{Field: f.name, Reason: reason})
		}
		*f.out = v
	}
	referrer, reason := referrerHost(a.Referrer)
	if reason != "" {
		drops = append(drops, AttributionDrop{Field: "referrer", Reason: reason})
	}
	kept.Referrer = referrer
	return kept, drops
}

// decoded is s with its %XX escapes decoded (twice-encoded ones too) and
// NFKC-normalized, so a fullwidth at sign or "%40" reads as "@". A "%" not
// starting an escape stays as written.
func decoded(s string) string {
	for range 3 {
		next := escape.ReplaceAllStringFunc(s, func(e string) string {
			v, err := url.PathUnescape(e)
			if err != nil {
				return e
			}
			return v
		})
		if next == s {
			break
		}
		s = next
	}
	return strings.TrimSpace(norm.NFKC.String(s))
}

func attributionText(in *string) (*string, string) {
	if in == nil {
		return nil, ""
	}
	if len(*in) > maxRawAttribution {
		return nil, "too_long"
	}
	v := decoded(*in)
	switch {
	case v == "":
		return nil, ""
	case len(v) > maxAttribution:
		return nil, "too_long"
	case !printable(v):
		return nil, "unprintable"
	case strings.Contains(v, "@") || cardguard.ContainsPAN(cardJoints.Replace(v)):
		return nil, "personal_data"
	}
	return &v, ""
}

func printable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// referrerHost keeps a referrer URL's host, never its path or query.
func referrerHost(in *string) (*string, string) {
	if in == nil || strings.TrimSpace(*in) == "" {
		return nil, ""
	}
	v := strings.TrimSpace(*in)
	if len(v) > maxRawAttribution {
		return nil, "too_long"
	}
	host := v
	if strings.Contains(v, "://") {
		u, err := url.Parse(v)
		if err != nil {
			return nil, "not_a_host"
		}
		host = u.Hostname()
	} else {
		if i := strings.IndexAny(host, "/?#"); i >= 0 {
			host = host[:i]
		}
		if strings.Count(host, ":") == 1 {
			host, _, _ = strings.Cut(host, ":")
		}
	}
	host, err := idna.Punycode.ToASCII(strings.TrimSuffix(norm.NFKC.String(host), "."))
	host = strings.ToLower(host)
	if err != nil || !hostShape.MatchString(host) {
		return nil, "not_a_host"
	}
	return &host, ""
}

// money is the registry's currencies: a purchase is in one, never in a
// merchant's unit.
var money = func() []string {
	var out []string
	for _, u := range currency.List() {
		out = append(out, u.Code)
	}
	return out
}()

// CheckoutCustomerHistory is the classification and purchase number used for
// a newly frozen purchase. The caller holds the customer's lock.
func CheckoutCustomerHistory(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID, now time.Time) (string, int32, error) {
	who, err := q.GetCheckoutCustomer(ctx, gen.GetCheckoutCustomerParams{MerchantID: merchantID, CustomerID: customerID, Money: money, At: now})
	return string(customerType(who)), who.Purchases + 1, err
}

// Brand normalizes and validates an originating site brand key (lowercase
// a-z0-9 and hyphens, <=63 chars), returning "" when empty or invalid.
func Brand(s string) string {
	b := billing.NormalizeMerchantSlug(s)
	if b == "" || billing.ValidateMerchantSlug(b) != nil {
		return ""
	}
	return b
}

// CheckoutRequestLocation gives the normalized, optional location and language
// fields stored for a customer present on checkout.
func CheckoutRequestLocation(facts RequestFacts) (*string, *string) {
	return optional(Country(facts.IPCountry)), optional(language(facts.Language))
}

// CheckoutRequestBrand gives the normalized, optional originating site brand
// key stored on a checkout session for customer notices.
func CheckoutRequestBrand(facts RequestFacts) *string {
	return optional(Brand(facts.Brand))
}

// customerType is who a checkout's customer is: reactivated when they had
// MRR and have none now, new on a first purchase without MRR history,
// returning otherwise.
func customerType(c gen.GetCheckoutCustomerRow) billing.CustomerType {
	switch {
	case c.HadMrr && !c.HasMrr:
		return billing.CustomerTypeReactivated
	case c.Purchases == 0 && !c.HadMrr:
		return billing.CustomerTypeNew
	}
	return billing.CustomerTypeReturning
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
