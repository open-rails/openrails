package scenarios_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type status string

type row struct {
	ID string
	At *time.Time
}

func TestEqualities(t *testing.T) {
	now, then := time.Now(), time.Now().UTC()
	require.Equal(t, now, then)                                             // want `require.Equal compares time.Time by representation`
	require.Equal(t, row{}, row{At: &now}, "rows")                          // want `require.Equal compares row by representation`
	require.Equalf(t, []time.Time{now}, []time.Time{then}, "at %s", "noon") // want `require.Equalf compares \[\]time.Time by representation`
	require.Exactly(t, map[string]time.Time{}, map[string]time.Time{})      // want `require.Exactly compares map\[string\]time.Time by representation`
	require.NotEqual(t, now, then)                                          // want `require.NotEqual compares time.Time by representation`
	assert.Equal(t, now, then)                                              // want `assert.Equal compares time.Time by representation`
	require.Equal(t, 5, int64(5))                                           // want `require.Equal compares int with int64, which never match`
	require.NotEqual(t, "paid", status("paid"))                             // want `require.NotEqual compares string with status, which never match`
	require.New(t).Equal(now, then)                                         // want `require.Equal compares time.Time by representation`

	require.Equal(t, 5, 5)
	require.Equal(t, status("paid"), status("paid"))
	require.Equal(t, nil, any(nil))
	require.Equal(t, any(5), int64(5))
	require.EqualValues(t, now, then)
	require.Equal(t, now, then) //openrails:testequal a wire format pins its zone
	require.Equal(t, 5, 5)      /* want "//openrails:testequal excepts nothing here; delete it" */ //openrails:testequal nothing to except
}
