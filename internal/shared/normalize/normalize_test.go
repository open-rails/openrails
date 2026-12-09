package normalize

import (
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestContainsControlChar(t *testing.T) {
	require.False(t, ContainsControlChar("plain text 123"))
	require.False(t, ContainsControlChar("héllo€world"))
	require.True(t, ContainsControlChar("bad\x00input"))
	require.True(t, ContainsControlChar("line1\nline2"))
	require.True(t, ContainsControlChar("tab\there"))
	require.True(t, ContainsControlChar("bell\x07"))
}

func TestTruncateUTF8Bytes(t *testing.T) {
	require.Equal(t, "", TruncateUTF8Bytes("hello", 0))
	require.Equal(t, "", TruncateUTF8Bytes("hello", -1))
	require.Equal(t, "hello", TruncateUTF8Bytes("hello", 10))
	require.Equal(t, "héllo", TruncateUTF8Bytes("héllo€world", 8))
	out := TruncateUTF8Bytes("ééééé", 5)
	require.True(t, utf8.ValidString(out))
	require.Equal(t, "éé", out)
}

func TestCleanText(t *testing.T) {
	require.Equal(t, "bad_input", CleanText("  bad_\r\n\tinput\x00  ", 64))
	require.Equal(t, "hello", CleanText("hello\xffworld", 5))
	out := CleanText("héllo€world", 8)
	require.True(t, utf8.ValidString(out))
	require.Equal(t, "héllo", out)
}
