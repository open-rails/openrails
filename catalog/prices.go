package catalog

// PriceKind identifies the commercial terms of a Price version.
type PriceKind string

const (
	PriceFixed   PriceKind = "fixed"
	PriceMetered PriceKind = "metered"
)

// MeteredPrice rates the usage a meter measures. It belongs to one Price.
type MeteredPrice struct {
	Meter string `json:"meter"`
	MeteredTerms
}

// MeteredTerms select and price measured usage. Usage an allowance with
// overage charge includes is not priced. Currency belongs to Price.
type MeteredTerms struct {
	Filter  map[string][]string `json:"filter,omitempty"`
	Pricing RatePrice           `json:"pricing"`
}
