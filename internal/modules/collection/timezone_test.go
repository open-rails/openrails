package collection

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveLocation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		inputs     []LocationInput
		merchantTZ string
		wantZone   string
	}{
		{
			name:     "US NYC ZIP",
			inputs:   []LocationInput{{Country: "US", State: "NY", PostalCode: "10001"}},
			wantZone: "America/New_York",
		},
		{
			name:     "US split-state FL Panhandle ZIP beats state",
			inputs:   []LocationInput{{Country: "US", State: "FL", PostalCode: "32501"}},
			wantZone: "America/Chicago",
		},
		{
			name:     "US split-state FL Miami ZIP",
			inputs:   []LocationInput{{Country: "US", State: "FL", PostalCode: "33101"}},
			wantZone: "America/New_York",
		},
		{
			name:     "US split-state El Paso TX ZIP",
			inputs:   []LocationInput{{Country: "US", State: "TX", PostalCode: "79901"}},
			wantZone: "America/Denver",
		},
		{
			name:     "US split-state Dallas TX ZIP",
			inputs:   []LocationInput{{Country: "US", State: "TX", PostalCode: "75201"}},
			wantZone: "America/Chicago",
		},
		{
			name:     "US Phoenix AZ ZIP",
			inputs:   []LocationInput{{Country: "US", State: "AZ", PostalCode: "85001"}},
			wantZone: "America/Phoenix",
		},
		{
			name:     "US North ID ZIP",
			inputs:   []LocationInput{{Country: "US", State: "ID", PostalCode: "83814"}},
			wantZone: "America/Los_Angeles",
		},
		{
			name:     "US Malheur OR ZIP",
			inputs:   []LocationInput{{Country: "US", State: "OR", PostalCode: "97914"}},
			wantZone: "America/Denver",
		},
		{
			name:     "US Honolulu HI ZIP",
			inputs:   []LocationInput{{Country: "US", PostalCode: "96813"}},
			wantZone: "Pacific/Honolulu",
		},
		{
			name:     "US Anchorage AK ZIP",
			inputs:   []LocationInput{{Country: "US", PostalCode: "99501"}},
			wantZone: "America/Anchorage",
		},
		{
			name:     "US state fallback without ZIP",
			inputs:   []LocationInput{{Country: "us", State: "ca"}},
			wantZone: "America/Los_Angeles",
		},
		{
			name:     "CA Toronto FSA",
			inputs:   []LocationInput{{Country: "CA", PostalCode: "M5V 3L9"}},
			wantZone: "America/Toronto",
		},
		{
			name:     "CA Vancouver FSA",
			inputs:   []LocationInput{{Country: "CA", PostalCode: "V6B 1A1"}},
			wantZone: "America/Vancouver",
		},
		{
			name:     "CA St Johns FSA",
			inputs:   []LocationInput{{Country: "CA", PostalCode: "A1A 1A1"}},
			wantZone: "America/St_Johns",
		},
		{
			name:     "CA province fallback",
			inputs:   []LocationInput{{Country: "CA", State: "AB"}},
			wantZone: "America/Edmonton",
		},
		{
			name:     "AU Perth postcode",
			inputs:   []LocationInput{{Country: "AU", PostalCode: "6000"}},
			wantZone: "Australia/Perth",
		},
		{
			name:     "AU Brisbane state",
			inputs:   []LocationInput{{Country: "AU", State: "QLD"}},
			wantZone: "Australia/Brisbane",
		},
		{
			name:     "BR Acre state",
			inputs:   []LocationInput{{Country: "BR", State: "AC"}},
			wantZone: "America/Rio_Branco",
		},
		{
			name:     "BR default",
			inputs:   []LocationInput{{Country: "BR"}},
			wantZone: "America/Sao_Paulo",
		},
		{
			name:     "MX Baja California",
			inputs:   []LocationInput{{Country: "MX", State: "BC"}},
			wantZone: "America/Tijuana",
		},
		{
			name:     "MX default",
			inputs:   []LocationInput{{Country: "MX"}},
			wantZone: "America/Mexico_City",
		},
		{
			name:     "GB single zone",
			inputs:   []LocationInput{{Country: "GB", PostalCode: "SW1A 1AA"}},
			wantZone: "Europe/London",
		},
		{
			name:     "JP single zone",
			inputs:   []LocationInput{{Country: "JP"}},
			wantZone: "Asia/Tokyo",
		},
		{
			name:     "DE single zone",
			inputs:   []LocationInput{{Country: "DE"}},
			wantZone: "Europe/Berlin",
		},
		{
			name: "priority picks first resolvable input",
			inputs: []LocationInput{
				{Country: "ZZ"},
				{Country: "US", PostalCode: "94105"},
				{Country: "GB"},
			},
			merchantTZ: "Europe/Paris",
			wantZone:   "America/Los_Angeles",
		},
		{
			name:       "falls back to merchant timezone",
			inputs:     []LocationInput{{Country: ""}},
			merchantTZ: "Europe/Berlin",
			wantZone:   "Europe/Berlin",
		},
		{
			name:       "falls back to UTC on invalid merchant timezone",
			inputs:     nil,
			merchantTZ: "Invalid/Zone",
			wantZone:   "UTC",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loc, zone := ResolveLocation(tc.inputs, tc.merchantTZ)
			require.NotNil(t, loc)
			require.Equal(t, tc.wantZone, zone)
		})
	}
}

func TestLocationInputJSONExtractors(t *testing.T) {
	t.Parallel()

	loc, ok := LocationInputFromBillingDetails([]byte(`{"name":"Alice","address":{"country":"US","state":"NY","postal_code":"10001"}}`))
	require.True(t, ok)
	require.Equal(t, LocationInput{Country: "US", State: "NY", PostalCode: "10001"}, loc)

	_, ok = LocationInputFromBillingDetails([]byte(`{"name":"Alice"}`))
	require.False(t, ok)

	loc, ok = LocationInputFromAddressJSON([]byte(`{"country":"CA","state":"ON","postal_code":"M5V 3L9"}`))
	require.True(t, ok)
	require.Equal(t, LocationInput{Country: "CA", State: "ON", PostalCode: "M5V 3L9"}, loc)

	_, ok = LocationInputFromAddressJSON(nil)
	require.False(t, ok)
}
