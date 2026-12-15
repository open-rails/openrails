package service

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
)

func TestSizeDuplicateRefundSlices(t *testing.T) {
	full := duplicateRefundSlice{paymentID: uuid.New(), amount: 1_000_000, whole: true}
	partial := duplicateRefundSlice{paymentID: uuid.New(), amount: 2_000_000}
	budget := int64(999_000)
	got := sizeDuplicateRefundSlices([]duplicateRefundSlice{full, partial}, budget, 10_000)
	want := []duplicateRefundSlice{{paymentID: partial.paymentID, amount: 990_000}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reserved slices = %+v, want %+v", got, want)
	}
}
