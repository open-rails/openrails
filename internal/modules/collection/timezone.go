package collection

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
)

// LocationInput carries coarse geographic hints (card billing address, customer
// tax address, or saved default address) used to infer a customer's local
// banking timezone deterministically.
type LocationInput struct {
	Country    string
	State      string
	PostalCode string
}

// LocationInputFromBillingDetails extracts a LocationInput from a
// billing.payment_methods.billing_details JSONB payload.
func LocationInputFromBillingDetails(raw []byte) (LocationInput, bool) {
	if len(raw) == 0 {
		return LocationInput{}, false
	}
	var payload struct {
		Address *struct {
			Country    string `json:"country"`
			State      string `json:"state"`
			PostalCode string `json:"postal_code"`
		} `json:"address"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Address == nil {
		return LocationInput{}, false
	}
	in := LocationInput{
		Country:    strings.TrimSpace(payload.Address.Country),
		State:      strings.TrimSpace(payload.Address.State),
		PostalCode: strings.TrimSpace(payload.Address.PostalCode),
	}
	if in.Country == "" && in.State == "" && in.PostalCode == "" {
		return LocationInput{}, false
	}
	return in, true
}

// LocationInputFromAddressJSON extracts a LocationInput from a
// billing.customers.tax_address or billing.customer_addresses.address JSONB
// payload.
func LocationInputFromAddressJSON(raw []byte) (LocationInput, bool) {
	if len(raw) == 0 {
		return LocationInput{}, false
	}
	var addr struct {
		Country    string `json:"country"`
		State      string `json:"state"`
		PostalCode string `json:"postal_code"`
	}
	if err := json.Unmarshal(raw, &addr); err != nil {
		return LocationInput{}, false
	}
	in := LocationInput{
		Country:    strings.TrimSpace(addr.Country),
		State:      strings.TrimSpace(addr.State),
		PostalCode: strings.TrimSpace(addr.PostalCode),
	}
	if in.Country == "" && in.State == "" && in.PostalCode == "" {
		return LocationInput{}, false
	}
	return in, true
}

var loadedLocations sync.Map // map[string]*time.Location

func loadLocationCached(name string) (*time.Location, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	if name == "UTC" || name == "Etc/UTC" {
		return time.UTC, true
	}
	if v, ok := loadedLocations.Load(name); ok {
		return v.(*time.Location), true
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	loadedLocations.Store(name, loc)
	return loc, true
}

// LoadTimezone loads an IANA timezone name, falling back to UTC if empty or
// invalid.
func LoadTimezone(name string) (*time.Location, string) {
	name = strings.TrimSpace(name)
	if name == "" || name == "UTC" || name == "Etc/UTC" {
		return time.UTC, "UTC"
	}
	if loc, ok := loadLocationCached(name); ok {
		return loc, name
	}
	return time.UTC, "UTC"
}

// ResolveLocation determines the customer's local banking timezone from an
// ordered list of coarse location hints, falling back to merchantTimezone and
// finally UTC.
func ResolveLocation(inputs []LocationInput, merchantTimezone string) (*time.Location, string) {
	for _, in := range inputs {
		if zone := resolveLocationZone(in); zone != "" {
			if loc, ok := loadLocationCached(zone); ok {
				return loc, zone
			}
		}
	}
	if zone := strings.TrimSpace(merchantTimezone); zone != "" {
		if loc, ok := loadLocationCached(zone); ok {
			if zone == "Etc/UTC" {
				return time.UTC, "UTC"
			}
			return loc, zone
		}
	}
	return time.UTC, "UTC"
}

func resolveLocationZone(in LocationInput) string {
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if country == "" {
		return ""
	}
	state := strings.ToUpper(strings.TrimSpace(in.State))
	postal := strings.ToUpper(strings.TrimSpace(in.PostalCode))

	switch country {
	case "US", "USA":
		return resolveUSZone(state, postal)
	case "CA", "CAN":
		return resolveCAZone(state, postal)
	case "AU", "AUS":
		return resolveAUZone(state, postal)
	case "BR", "BRA":
		return resolveBRZone(state)
	case "MX", "MEX":
		return resolveMXZone(state)
	}
	return singleZoneCountries[country]
}

// resolveUSZone maps a US 5-digit ZIP prefix or state code to an IANA zone.
// ZIP prefix takes precedence so split-timezone states (e.g. El Paso TX,
// Pensacola FL, Western KY/TN/IN/SD/ND/KS/NE, North ID, Malheur OR) resolve
// to the right local morning window.
func resolveUSZone(state, postal string) string {
	if z := resolveUSZipZone(postal); z != "" {
		return z
	}
	if z, ok := usStateZones[state]; ok {
		return z
	}
	return ""
}

func resolveUSZipZone(postal string) string {
	digits := leadingDigits(postal, 5)
	if len(digits) < 3 {
		return ""
	}
	prefix, err := strconv.Atoi(digits[:3])
	if err != nil {
		return ""
	}
	switch {
	case prefix >= 6 && prefix <= 9:
		return "America/Puerto_Rico"
	case prefix >= 10 && prefix <= 323:
		return "America/New_York"
	case prefix >= 324 && prefix <= 325:
		return "America/Chicago"
	case prefix >= 326 && prefix <= 349:
		return "America/New_York"
	case prefix >= 350 && prefix <= 375:
		return "America/Chicago"
	case prefix >= 376 && prefix <= 379:
		return "America/New_York"
	case prefix >= 380 && prefix <= 399:
		return "America/Chicago"
	case prefix >= 400 && prefix <= 418:
		return "America/New_York"
	case prefix >= 420 && prefix <= 424:
		return "America/Chicago"
	case prefix >= 425 && prefix <= 462:
		return "America/New_York"
	case prefix >= 463 && prefix <= 464:
		return "America/Chicago"
	case prefix >= 465 && prefix <= 475:
		return "America/New_York"
	case prefix >= 476 && prefix <= 477:
		return "America/Chicago"
	case prefix >= 478 && prefix <= 499:
		return "America/New_York"
	case prefix >= 500 && prefix <= 574:
		return "America/Chicago"
	case prefix >= 575 && prefix <= 577:
		return "America/Denver"
	case prefix >= 580 && prefix <= 585:
		return "America/Chicago"
	case prefix >= 586 && prefix <= 599:
		return "America/Denver"
	case prefix >= 600 && prefix <= 676:
		return "America/Chicago"
	case prefix >= 677 && prefix <= 679:
		return "America/Denver"
	case prefix >= 680 && prefix <= 689:
		return "America/Chicago"
	case prefix >= 690 && prefix <= 693:
		return "America/Denver"
	case prefix >= 700 && prefix <= 797:
		return "America/Chicago"
	case prefix >= 798 && prefix <= 837:
		return "America/Denver"
	case prefix == 838:
		return "America/Los_Angeles"
	case prefix >= 840 && prefix <= 847:
		return "America/Denver"
	case prefix >= 850 && prefix <= 865:
		return "America/Phoenix"
	case prefix >= 870 && prefix <= 885:
		return "America/Denver"
	case prefix >= 889 && prefix <= 961:
		return "America/Los_Angeles"
	case prefix >= 967 && prefix <= 968:
		return "Pacific/Honolulu"
	case prefix == 969:
		return "Pacific/Guam"
	case prefix >= 970 && prefix <= 978:
		return "America/Los_Angeles"
	case prefix == 979:
		return "America/Denver"
	case prefix >= 980 && prefix <= 994:
		return "America/Los_Angeles"
	case prefix >= 995 && prefix <= 999:
		return "America/Anchorage"
	default:
		return ""
	}
}

func leadingDigits(s string, maxLen int) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxLen; i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		} else if b.Len() > 0 {
			break
		}
	}
	return b.String()
}

var usStateZones = map[string]string{
	"AL": "America/Chicago",
	"AK": "America/Anchorage",
	"AZ": "America/Phoenix",
	"AR": "America/Chicago",
	"CA": "America/Los_Angeles",
	"CO": "America/Denver",
	"CT": "America/New_York",
	"DE": "America/New_York",
	"DC": "America/New_York",
	"FL": "America/New_York",
	"GA": "America/New_York",
	"HI": "Pacific/Honolulu",
	"ID": "America/Denver",
	"IL": "America/Chicago",
	"IN": "America/New_York",
	"IA": "America/Chicago",
	"KS": "America/Chicago",
	"KY": "America/New_York",
	"LA": "America/Chicago",
	"ME": "America/New_York",
	"MD": "America/New_York",
	"MA": "America/New_York",
	"MI": "America/New_York",
	"MN": "America/Chicago",
	"MS": "America/Chicago",
	"MO": "America/Chicago",
	"MT": "America/Denver",
	"NE": "America/Chicago",
	"NV": "America/Los_Angeles",
	"NH": "America/New_York",
	"NJ": "America/New_York",
	"NM": "America/Denver",
	"NY": "America/New_York",
	"NC": "America/New_York",
	"ND": "America/Chicago",
	"OH": "America/New_York",
	"OK": "America/Chicago",
	"OR": "America/Los_Angeles",
	"PA": "America/New_York",
	"RI": "America/New_York",
	"SC": "America/New_York",
	"SD": "America/Chicago",
	"TN": "America/Chicago",
	"TX": "America/Chicago",
	"UT": "America/Denver",
	"VT": "America/New_York",
	"VA": "America/New_York",
	"WA": "America/Los_Angeles",
	"WV": "America/New_York",
	"WI": "America/Chicago",
	"WY": "America/Denver",
	"PR": "America/Puerto_Rico",
	"VI": "America/Puerto_Rico",
	"GU": "Pacific/Guam",
	"MP": "Pacific/Guam",
	"AS": "Pacific/Pago_Pago",
}

func resolveCAZone(state, postal string) string {
	if len(postal) > 0 {
		switch postal[0] {
		case 'A':
			return "America/St_Johns"
		case 'B', 'C', 'E':
			return "America/Halifax"
		case 'G', 'H', 'J', 'K', 'L', 'M', 'N', 'P':
			return "America/Toronto"
		case 'R':
			return "America/Winnipeg"
		case 'S':
			return "America/Regina"
		case 'T':
			return "America/Edmonton"
		case 'V':
			return "America/Vancouver"
		case 'X':
			return "America/Yellowknife"
		case 'Y':
			return "America/Whitehorse"
		}
	}
	if z, ok := caProvinceZones[state]; ok {
		return z
	}
	return ""
}

var caProvinceZones = map[string]string{
	"NL": "America/St_Johns",
	"NS": "America/Halifax",
	"PE": "America/Halifax",
	"NB": "America/Halifax",
	"QC": "America/Toronto",
	"ON": "America/Toronto",
	"MB": "America/Winnipeg",
	"SK": "America/Regina",
	"AB": "America/Edmonton",
	"BC": "America/Vancouver",
	"NT": "America/Yellowknife",
	"NU": "America/Yellowknife",
	"YT": "America/Whitehorse",
}

func resolveAUZone(state, postal string) string {
	if z, ok := auStateZones[state]; ok {
		return z
	}
	digits := leadingDigits(postal, 4)
	if len(digits) == 4 {
		switch digits[0] {
		case '0':
			return "Australia/Darwin"
		case '2':
			return "Australia/Sydney"
		case '3':
			return "Australia/Melbourne"
		case '4':
			return "Australia/Brisbane"
		case '5':
			return "Australia/Adelaide"
		case '6':
			return "Australia/Perth"
		case '7':
			return "Australia/Hobart"
		}
	}
	return "Australia/Sydney"
}

var auStateZones = map[string]string{
	"NSW": "Australia/Sydney",
	"ACT": "Australia/Sydney",
	"VIC": "Australia/Melbourne",
	"QLD": "Australia/Brisbane",
	"SA":  "Australia/Adelaide",
	"WA":  "Australia/Perth",
	"TAS": "Australia/Hobart",
	"NT":  "Australia/Darwin",
}

func resolveBRZone(state string) string {
	switch state {
	case "AC":
		return "America/Rio_Branco"
	case "AM", "MT", "MS", "RO", "RR":
		return "America/Manaus"
	default:
		return "America/Sao_Paulo"
	}
}

func resolveMXZone(state string) string {
	switch state {
	case "BC", "BCN":
		return "America/Tijuana"
	case "SON":
		return "America/Hermosillo"
	case "BCS", "CHH", "NAY", "SIN":
		return "America/Mazatlan"
	case "ROO", "QROO", "QR":
		return "America/Cancun"
	default:
		return "America/Mexico_City"
	}
}

var singleZoneCountries = map[string]string{
	// Europe
	"GB": "Europe/London",
	"UK": "Europe/London",
	"IE": "Europe/Dublin",
	"FR": "Europe/Paris",
	"DE": "Europe/Berlin",
	"NL": "Europe/Amsterdam",
	"BE": "Europe/Brussels",
	"LU": "Europe/Luxembourg",
	"CH": "Europe/Zurich",
	"AT": "Europe/Vienna",
	"IT": "Europe/Rome",
	"ES": "Europe/Madrid",
	"PT": "Europe/Lisbon",
	"SE": "Europe/Stockholm",
	"NO": "Europe/Oslo",
	"DK": "Europe/Copenhagen",
	"FI": "Europe/Helsinki",
	"PL": "Europe/Warsaw",
	"CZ": "Europe/Prague",
	"SK": "Europe/Bratislava",
	"HU": "Europe/Budapest",
	"RO": "Europe/Bucharest",
	"BG": "Europe/Sofia",
	"GR": "Europe/Athens",
	"HR": "Europe/Zagreb",
	"SI": "Europe/Ljubljana",
	"EE": "Europe/Tallinn",
	"LV": "Europe/Riga",
	"LT": "Europe/Vilnius",
	"IS": "Atlantic/Reykjavik",
	"TR": "Europe/Istanbul",
	"UA": "Europe/Kyiv",
	"CY": "Asia/Nicosia",
	"MT": "Europe/Malta",
	// Americas
	"AR": "America/Argentina/Buenos_Aires",
	"CL": "America/Santiago",
	"CO": "America/Bogota",
	"PE": "America/Lima",
	"UY": "America/Montevideo",
	"CR": "America/Costa_Rica",
	"PA": "America/Panama",
	"EC": "America/Guayaquil",
	"DO": "America/Santo_Domingo",
	"PR": "America/Puerto_Rico",
	"JM": "America/Jamaica",
	// APAC
	"JP": "Asia/Tokyo",
	"KR": "Asia/Seoul",
	"SG": "Asia/Singapore",
	"HK": "Asia/Hong_Kong",
	"TW": "Asia/Taipei",
	"CN": "Asia/Shanghai",
	"IN": "Asia/Kolkata",
	"NZ": "Pacific/Auckland",
	"PH": "Asia/Manila",
	"MY": "Asia/Kuala_Lumpur",
	"TH": "Asia/Bangkok",
	"VN": "Asia/Ho_Chi_Minh",
	"PK": "Asia/Karachi",
	"BD": "Asia/Dhaka",
	"LK": "Asia/Colombo",
	"ID": "Asia/Jakarta",
	// Middle East & Africa
	"IL": "Asia/Jerusalem",
	"AE": "Asia/Dubai",
	"SA": "Asia/Riyadh",
	"QA": "Asia/Qatar",
	"KW": "Asia/Kuwait",
	"ZA": "Africa/Johannesburg",
	"EG": "Africa/Cairo",
	"NG": "Africa/Lagos",
	"KE": "Africa/Nairobi",
	"MA": "Africa/Casablanca",
}
