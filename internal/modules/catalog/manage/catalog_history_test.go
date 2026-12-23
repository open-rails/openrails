package manage

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/history"
)

func TestCatalogShippingFieldsExportAndReportChanges(t *testing.T) {
	product := productObject("book")
	ship := catalog.ShippingSpec{WeightGrams: new(450), RequiresSignature: true}
	decl := catalog.ApplyProduct{DisplayName: catalog.Value("Book"), ShippingProfile: catalog.Value("books"), ShippingSpec: catalog.Value(ship)}
	fields, err := documentProductFields("book", decl, currency.Registry{})
	require.NoError(t, err)
	before := catalogState{product: {fields: fields}}
	document, err := catalogDocument(before, false, currency.Registry{})
	require.NoError(t, err)
	require.Equal(t, catalog.Value("books"), document.Products["book"].ShippingProfile)
	require.Equal(t, catalog.Value(ship), document.Products["book"].ShippingSpec)

	ship.WeightGrams = new(500)
	decl.ShippingSpec = catalog.Value(ship)
	fields, err = documentProductFields("book", decl, currency.Registry{})
	require.NoError(t, err)
	after := catalogState{product: {fields: fields}}
	entries, err := catalogHistory(before, after, nil, nil, "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Contains(t, entries[0].Changes.(history.Fields).Fields, "shipping_spec")
}

func snakeFieldName(name string) string {
	var b strings.Builder
	for i, r := range name {
		if i > 0 && unicode.IsUpper(r) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func TestStoredProductFieldsParity(t *testing.T) {
	metadata := map[string]bool{
		"ID": true, "MerchantID": true, "Key": true, "Revision": true,
		"CreatedAt": true, "UpdatedAt": true, "DeletedAt": true,
	}
	var stored []string
	bp := reflect.TypeFor[gen.BillingProduct]()
	for i := range bp.NumField() {
		f := bp.Field(i)
		if !metadata[f.Name] {
			stored = append(stored, snakeFieldName(f.Name))
		}
	}
	require.NotEmpty(t, stored)

	// 1. catalogFields[CatalogObjectProduct] covers every stored mutable product column.
	require.ElementsMatch(t, stored, catalogFields[billing.CatalogObjectProduct])

	// 2. ListCatalogStateProductsRow selects every stored mutable product column.
	var stateCols []string
	sr := reflect.TypeFor[gen.ListCatalogStateProductsRow]()
	for i := range sr.NumField() {
		f := sr.Field(i)
		if !metadata[f.Name] {
			stateCols = append(stateCols, snakeFieldName(f.Name))
		}
	}
	require.ElementsMatch(t, stored, stateCols)

	// 3. PatchProductParams accepts every stored mutable product column.
	patchCols := map[string]bool{}
	pp := reflect.TypeFor[gen.PatchProductParams]()
	for i := range pp.NumField() {
		patchCols[snakeFieldName(pp.Field(i).Name)] = true
	}
	for _, col := range stored {
		require.True(t, patchCols[col], "PatchProductParams missing stored product field %q", col)
	}

	// 4. billing.UpdateProductParams exposes every stored mutable product column.
	var wireCols []string
	up := reflect.TypeFor[billing.UpdateProductParams]()
	for i := range up.NumField() {
		tag := strings.Split(up.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "expected_revision" {
			continue
		}
		wireCols = append(wireCols, tag)
	}
	require.ElementsMatch(t, stored, wireCols)

	// 5. productStateFields and productEditFields agree on every stored mutable field.
	ship := catalog.ShippingSpec{WeightGrams: new(320), LengthMM: new(200), RequiresSignature: true}
	shipRaw, err := json.Marshal(ship)
	require.NoError(t, err)
	creditRaw := json.RawMessage(`{"currency":"USD","amount":5000000,"expires_after_days":30}`)
	tierGroup := "plans"
	ownership := string(catalog.OwnershipUnique)
	taxCode := "digital"
	shipProfile := "standard"
	row := gen.ListCatalogStateProductsRow{
		ID:                   uuid.New(),
		Key:                  "book",
		DisplayName:          "Book",
		Description:          "Hardcover",
		TierGroup:            &tierGroup,
		TierRank:             2,
		Archived:             true,
		Ownership:            &ownership,
		TaxCode:              &taxCode,
		ShippingProfile:      &shipProfile,
		ShippingSpec:         shipRaw,
		Entitlements:         []string{"reader"},
		RequiredEntitlements: []string{"member"},
		CreditGrant:          creditRaw,
		Revision:             3,
	}
	stateFields, err := productStateFields(row, currency.Registry{})
	require.NoError(t, err)

	req, err := productPatch(billing.UpdateProductParams{
		DisplayName:          catalog.Value("Book"),
		Description:          catalog.Value("Hardcover"),
		TierGroup:            catalog.Value("plans"),
		TierRank:             catalog.Value(2),
		Archived:             catalog.Value(true),
		Ownership:            catalog.Value(catalog.OwnershipUnique),
		TaxCode:              catalog.Value("digital"),
		ShippingProfile:      catalog.Value("standard"),
		ShippingSpec:         catalog.Value(ship),
		Entitlements:         catalog.Value([]string{"reader"}),
		RequiredEntitlements: catalog.Value([]string{"member"}),
		CreditGrant:          catalog.Value(catalog.CreditGrantSpec{Currency: "USD", Amount: new(catalog.Decimal("5")), ExpiresAfterDays: new(30)}),
	})
	require.NoError(t, err)
	editFields, err := productEditFields(t.Context(), nil, req)
	require.NoError(t, err)

	for _, col := range stored {
		require.Contains(t, stateFields, col, "productStateFields missing %q", col)
		require.Contains(t, editFields, col, "productEditFields missing %q", col)
		require.Equal(t, string(stateFields[col]), string(editFields[col]), "field %q mismatch between state and edit planner", col)
	}

	// 6. Shipping-only and tax_code-only edits are substantive for admission,
	//    recorded in history, and tax_code is kept out of the public document shape.
	obj := productObject("book")
	base := &catalogObjectState{revision: 3, productID: row.ID, fields: stateFields}
	for _, tc := range []struct {
		name   string
		params billing.UpdateProductParams
		field  string
	}{
		{"shipping_profile_set", billing.UpdateProductParams{ShippingProfile: catalog.Value("express")}, "shipping_profile"},
		{"shipping_profile_clear", billing.UpdateProductParams{ShippingProfile: catalog.Null[string]()}, "shipping_profile"},
		{"shipping_spec_set", billing.UpdateProductParams{ShippingSpec: catalog.Value(catalog.ShippingSpec{WeightGrams: new(500)})}, "shipping_spec"},
		{"shipping_spec_clear", billing.UpdateProductParams{ShippingSpec: catalog.Null[catalog.ShippingSpec]()}, "shipping_spec"},
		{"tax_code_set", billing.UpdateProductParams{TaxCode: catalog.Value("physical")}, "tax_code"},
		{"tax_code_clear", billing.UpdateProductParams{TaxCode: catalog.Null[string]()}, "tax_code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			patch, err := productPatch(tc.params)
			require.NoError(t, err)
			planned, err := productEditFields(t.Context(), nil, patch)
			require.NoError(t, err)
			require.True(t, catalogFieldsChanged(obj, base, planned), "admission planner must admit %s", tc.field)

			nextFields := make(map[string]json.RawMessage, len(stateFields))
			for k, v := range stateFields {
				nextFields[k] = v
			}
			for k, v := range planned {
				nextFields[k] = v
			}
			entries, err := catalogHistory(
				catalogState{obj: base},
				catalogState{obj: {revision: 4, productID: row.ID, fields: nextFields}},
				nil, nil, "",
			)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Contains(t, entries[0].Changes.(history.Fields).Fields, tc.field)
		})
	}

	// Document export omits tax_code (not in public catalog.ApplyProduct) while keeping shipping fields.
	liveRow := row
	liveRow.Archived = false
	liveFields, err := productStateFields(liveRow, currency.Registry{})
	require.NoError(t, err)
	doc, err := catalogDocument(catalogState{obj: {revision: 3, productID: row.ID, fields: liveFields}}, false, currency.Registry{})
	require.NoError(t, err)
	require.Equal(t, catalog.Value("standard"), doc.Products["book"].ShippingProfile)
	require.Equal(t, catalog.Value(ship), doc.Products["book"].ShippingSpec)
	rawDoc, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NotContains(t, string(rawDoc), "tax_code")

	// Price edit planner covers all mutable fields of billing.UpdatePriceParams.
	var priceWireCols []string
	upp := reflect.TypeFor[billing.UpdatePriceParams]()
	for i := range upp.NumField() {
		tag := strings.Split(upp.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "expected_revision" {
			continue
		}
		priceWireCols = append(priceWireCols, tag)
	}
	slices.Sort(priceWireCols)
	require.Equal(t, []string{"archived", "effective_until", "sell_via"}, priceWireCols)
}

// moveState is a catalog with one product and its price key, each archived or
// not, the key's current version named by its public id.
func moveState(productArchived, priceArchived bool, price billing.PriceID) catalogState {
	return catalogState{
		productObject("solo"): {fields: map[string]json.RawMessage{"archived": catalogJSON(productArchived), "entitlements": catalogJSON([]string{})}},
		priceObject("solo", "monthly"): {priceID: uuid.NewSHA1(uuid.Nil, []byte(price)), publicID: price,
			fields: map[string]json.RawMessage{"kind": catalogJSON(catalog.PriceFixed), "archived": catalogJSON(priceArchived)}},
	}
}

func movedTo(t *testing.T, before, after catalogState) (history.Move, bool) {
	t.Helper()
	return priceMove(priceObject("solo", "monthly"), before, after)
}

func TestAPriceKeysFirstVersionMovesTheKeyToItsPublicID(t *testing.T) {
	entries, err := catalogHistory(catalogState{}, moveState(false, false, "solo:monthly:v1"), nil, nil, "")
	if err != nil {
		t.Fatalf("a new price key records its history: %v", err)
	}
	var prices []history.Entry
	for _, e := range entries {
		if e.ObjectType == billing.LogObjectPrice {
			prices = append(prices, e)
		}
	}
	if len(prices) != 1 || prices[0].Action != billing.LogActionCreate {
		t.Fatalf("one entry creates the price and moves its key: %+v", prices)
	}
	payload := prices[0].Changes.(history.Fields)
	if payload.Move == nil || payload.Move.PriceID != "solo:monthly:v1" || payload.Move.Archived {
		t.Fatalf("the key moves to its first version: %+v", payload)
	}
}

func TestAKeyThatStopsNamingAPriceNamesTheOneItNamed(t *testing.T) {
	// The product is archived as the key gets a new version: from then the
	// key names nothing, having named v1.
	move, moved := movedTo(t, moveState(false, false, "solo:monthly:v1"), moveState(true, false, "solo:monthly:v2"))
	if !moved || move.PriceID != "solo:monthly:v1" || !move.Archived {
		t.Fatalf("the move names v1, archived: %+v", move)
	}
	// A version created while the product is archived moves nothing: the key
	// named nothing before and names nothing after.
	if move, moved := movedTo(t, moveState(true, false, "solo:monthly:v1"), moveState(true, false, "solo:monthly:v2")); moved {
		t.Fatalf("no move while the key names nothing: %+v", move)
	}
	move, moved = movedTo(t, moveState(true, false, "solo:monthly:v2"), moveState(false, false, "solo:monthly:v2"))
	if !moved || move.PriceID != "solo:monthly:v2" || move.Archived {
		t.Fatalf("unarchiving the product moves the key back to v2: %+v", move)
	}
	move, moved = movedTo(t, moveState(false, false, "solo:monthly:v2"), catalogState{productObject("solo"): moveState(false, false, "")[productObject("solo")]})
	if !moved || move.PriceID != "solo:monthly:v2" || !move.Archived {
		t.Fatalf("a deleted price leaves its key naming nothing: %+v", move)
	}
}

func TestProductArchiveKeepsTheMeteredPriceCurrent(t *testing.T) {
	before := moveState(false, false, "solo:monthly:v1")
	after := moveState(true, false, "solo:monthly:v1")
	key := priceObject("solo", "monthly")
	before[key].fields["kind"] = catalogJSON(catalog.PriceMetered)
	after[key].fields["kind"] = catalogJSON(catalog.PriceMetered)
	if move, moved := movedTo(t, before, after); moved {
		t.Fatalf("archiving the product moved the metered price: %+v", move)
	}
}

func TestCatalogHistoryFoldsPriceMovesIntoObjectChanges(t *testing.T) {
	active := moveState(false, false, "solo:monthly:v1")
	updated := moveState(false, false, "solo:monthly:v2")
	active[priceObject("solo", "monthly")].fields["unit_amount"] = catalogJSON("1000000")
	updated[priceObject("solo", "monthly")].fields["unit_amount"] = catalogJSON("2000000")
	deleted := catalogState{productObject("solo"): active[productObject("solo")]}
	for _, test := range []struct {
		name          string
		before, after catalogState
		action        billing.LogAction
		price         billing.PriceID
		archived      bool
	}{
		{"update", active, updated, billing.LogActionUpdate, "solo:monthly:v2", false},
		{"archive", moveState(false, false, "solo:monthly:v1"), moveState(false, true, "solo:monthly:v1"), billing.LogActionArchive, "solo:monthly:v1", true},
		{"unarchive", moveState(false, true, "solo:monthly:v1"), moveState(false, false, "solo:monthly:v1"), billing.LogActionUnarchive, "solo:monthly:v1", false},
		{"delete", active, deleted, billing.LogActionDelete, "solo:monthly:v1", true},
		{"product archive", moveState(false, false, "solo:monthly:v1"), moveState(true, false, "solo:monthly:v1"), billing.LogActionMove, "solo:monthly:v1", true},
		{"product unarchive", moveState(true, false, "solo:monthly:v1"), moveState(false, false, "solo:monthly:v1"), billing.LogActionMove, "solo:monthly:v1", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			entries, err := catalogHistory(test.before, test.after, nil, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			var prices []history.Entry
			for _, entry := range entries {
				if entry.ObjectType == billing.LogObjectPrice {
					prices = append(prices, entry)
				}
			}
			if len(prices) != 1 || prices[0].Action != test.action || prices[0].ObjectID != "solo:monthly" {
				t.Fatalf("one price entry: %+v", prices)
			}
			var move history.Move
			if test.action == billing.LogActionMove {
				move = prices[0].Changes.(history.Move)
			} else {
				payload := prices[0].Changes.(history.Fields)
				if payload.Move == nil {
					t.Fatal("price change lacks its move")
				}
				move = *payload.Move
				raw, err := json.Marshal(move)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				if len(fields) != 2 {
					t.Fatalf("folded move carries only price_id and archived: %s", raw)
				}
			}
			if move.PriceID != test.price || move.Archived != test.archived {
				t.Fatalf("wrong movement: %+v", move)
			}
		})
	}
}
