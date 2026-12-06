package billing

import (
	"crypto/rand"
	"encoding/base64"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestHostEventIDPrefixes(t *testing.T) {
	u := uuid.New()
	id := HostEventID(u)
	require.Equal(t, "evt_"+u.String(), id.String())

	parsed, err := ParseHostEventID("evt_" + u.String())
	require.NoError(t, err)
	require.Equal(t, id, parsed)

	// Retained legacy hev_ rows within retention remain valid on parse.
	legacy, err := ParseHostEventID("hev_" + u.String())
	require.NoError(t, err)
	require.Equal(t, id, legacy)

	var unmarshaled HostEventID
	require.NoError(t, unmarshaled.UnmarshalText([]byte("hev_"+u.String())))
	require.Equal(t, id, unmarshaled)

	marshaled, err := unmarshaled.MarshalText()
	require.NoError(t, err)
	require.Equal(t, "evt_"+u.String(), string(marshaled))

	for _, bad := range []string{u.String(), "ntf_" + u.String(), "evt_not-a-uuid", "hev_not-a-uuid"} {
		_, err := ParseHostEventID(bad)
		require.Error(t, err, bad)
	}
}

func TestHostEventTypesMatchesConstants(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "host_events.go", nil, 0)
	require.NoError(t, err)

	var declared []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			ident, ok := vs.Type.(*ast.Ident)
			if !ok || ident.Name != "HostEventType" {
				continue
			}
			for _, val := range vs.Values {
				lit, ok := val.(*ast.BasicLit)
				require.True(t, ok)
				declared = append(declared, strings.Trim(lit.Value, `"`))
			}
		}
	}
	slices.Sort(declared)

	got := HostEventTypes()
	require.NotEmpty(t, got)
	gotStrings := make([]string, len(got))
	for i, et := range got {
		gotStrings[i] = string(et)
	}
	require.True(t, slices.IsSorted(gotStrings), "HostEventTypes must be sorted")
	require.Equal(t, declared, gotStrings, "HostEventTypes must list every HostEventType constant")

	// Returned slice must be a defensive copy.
	got[0] = "mutated"
	require.NotEqual(t, HostEventType("mutated"), HostEventTypes()[0])
}

func TestSignStandardWebhook(t *testing.T) {
	raw1 := make([]byte, 32)
	raw2 := make([]byte, 32)
	_, err := rand.Read(raw1)
	require.NoError(t, err)
	_, err = rand.Read(raw2)
	require.NoError(t, err)

	s1 := "whsec_" + base64.StdEncoding.EncodeToString(raw1)
	s2 := "whsec_" + base64.StdEncoding.EncodeToString(raw2)
	ts := time.Unix(1735689600, 0).UTC()
	payload := []byte(`{"id":"evt_1","type":"invoice.paid"}`)

	sigSingle := SignStandardWebhook("msg_1", ts, payload, s1)
	require.True(t, strings.HasPrefix(sigSingle, "v1,"))
	require.NotContains(t, sigSingle, " ")

	sigDual := SignStandardWebhook("msg_1", ts, payload, s2, s1)
	parts := strings.Split(sigDual, " ")
	require.Len(t, parts, 2)
	require.True(t, strings.HasPrefix(parts[0], "v1,"))
	require.Equal(t, sigSingle, parts[1])

	// Empty and invalid secrets are skipped cleanly.
	require.Equal(t, sigSingle, SignStandardWebhook("msg_1", ts, payload, "", "not-valid-base64!!!", s1))
	require.Empty(t, SignStandardWebhook("msg_1", ts, payload))
}
