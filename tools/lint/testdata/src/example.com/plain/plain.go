package plain

import (
	"time"

	"github.com/stretchr/testify/require"
)

func check(t require.TestingT) { require.Equal(t, time.Now(), time.Now()) }
