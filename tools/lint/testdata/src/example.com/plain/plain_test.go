package plain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlain(t *testing.T) {
	require.Equal(t, time.Now(), time.Now()) // want `require.Equal compares time.Time by representation`
}

func helper(t *testing.T) {
	require.Equal(t, time.Now(), time.Now()) // want `require.Equal compares time.Time by representation`
}
