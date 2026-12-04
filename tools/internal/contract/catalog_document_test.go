package contract

import (
	"slices"
	"testing"
)

// Each document mirror has its catalog type's members, less those a document
// writes in their place, plus those.
func TestDocumentMirrorsMatchTheirTypes(t *testing.T) {
	names := func(fields []field) []string {
		var out []string
		for _, f := range fields {
			out = append(out, f.name)
		}
		slices.Sort(out)
		return out
	}
	for _, d := range documentMirrors {
		want := slices.DeleteFunc(names(fieldsOf(d.native)), func(name string) bool { return slices.Contains(d.drop, name) })
		want = append(want, d.add...)
		slices.Sort(want)
		if got := names(fieldsOf(d.mirror)); !slices.Equal(got, want) {
			t.Errorf("%s: members %v, want %v as %s", d.mirror, got, want, d.native)
		}
	}
}
