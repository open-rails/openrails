package mrrhistory

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// sortedKeys is m's keys in order: uuids by their bytes, as PostgreSQL
// orders them.
func sortedKeys[K uuid.UUID | string, V any](m map[K]V) []K {
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b K) int {
		switch x := any(a).(type) {
		case uuid.UUID:
			y := any(b).(uuid.UUID)
			return bytes.Compare(x[:], y[:])
		default:
			return strings.Compare(any(a).(string), any(b).(string))
		}
	})
	return keys
}

func sortedUnique(ids []uuid.UUID) []uuid.UUID {
	set := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return sortedKeys(set)
}

// truncate is t at the microsecond PostgreSQL stores.
func truncate(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

func truncatePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := truncate(*t)
	return &v
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

func sameString(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func sameUUID(a, b *uuid.UUID) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func sameInt32(a, b *int32) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func sameInt64(a, b *int64) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
