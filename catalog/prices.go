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

// MeteredTerms select and price measured usage. Included is usage free
// before the price applies, per period (and per matrix cell), in micro-units
// (Unit) of the price's units: units of divide_by for a per-unit price.
// Currency belongs to Price.
type MeteredTerms struct {
	Filter   map[string][]string `json:"filter,omitempty"`
	Included int64               `json:"included,omitempty,string"`
	Pricing  RatePrice           `json:"pricing"`
}
