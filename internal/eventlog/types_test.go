package eventlog

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"

	shared "github.com/open-rails/helpers/eventlog"
	"github.com/stretchr/testify/require"
)

// Every HostEventType constant billing declares is a type the stream carries.
func TestHostTypesCoverBilling(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "../../billing/host_events.go", nil, parser.SkipObjectResolution)
	require.NoError(t, err)
	declared := 0
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			v := s.(*ast.ValueSpec)
			if id, ok := v.Type.(*ast.Ident); !ok || id.Name != "HostEventType" {
				continue
			}
			for _, value := range v.Values {
				name, err := strconv.Unquote(value.(*ast.BasicLit).Value)
				require.NoError(t, err)
				require.True(t, hostTypes[name], "%s is missing from hostTypes", name)
				declared++
			}
		}
	}
	require.Equal(t, declared, len(hostTypes))
}

func TestNormalizeQueryRefusesTypesTheStreamNeverCarries(t *testing.T) {
	q, err := normalizeQuery(shared.Query{Types: []string{"invoice.paid", "balance.low", "invoice.paid"}})
	require.NoError(t, err)
	require.Equal(t, []string{"balance.low", "invoice.paid"}, q.Types)
	for typ, message := range map[string]string{
		"balance_low":        "eventlog: invalid query: type balance_low is a customer notification; the event stream carries balance.low",
		"subscription_ended": "eventlog: invalid query: type subscription_ended is a customer notification; the event stream carries subscription.ended",
		"usage_charged":      "eventlog: invalid query: the event stream carries no type usage_charged",
		"customer.signed_in": "eventlog: invalid query: the event stream carries no type customer.signed_in",
	} {
		_, err := normalizeQuery(shared.Query{Types: []string{"invoice.paid", typ}})
		require.True(t, errors.Is(err, shared.ErrInvalidQuery), typ)
		require.EqualError(t, err, message)
	}
}
