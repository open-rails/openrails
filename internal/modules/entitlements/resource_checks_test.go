package entitlements

import (
	"testing"

	"github.com/google/uuid"
)

func TestFoldHeldKeepsTheMostSeats(t *testing.T) {
	customer := uuid.New()
	five := 5
	rows := foldHeld([]Held{
		{Customer: customer, Key: "a"},
		{Customer: customer, Key: "a", Seats: &five},
		{Customer: customer, Key: "b", Seats: &five},
		{Customer: customer, Key: "b"},
		{Customer: customer, Key: "c"},
	})
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	for _, r := range rows[:2] {
		if r.Seats == nil || *r.Seats != 5 {
			t.Fatalf("%s lost its seats: %+v", r.Key, r.Seats)
		}
	}
	if rows[2].Seats != nil {
		t.Fatalf("c gained seats: %+v", rows[2].Seats)
	}
}
