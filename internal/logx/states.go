package logx

import "sync"

// States remembers the state each key last logged, so a condition that
// holds logs once and again only when it changes. The zero value is ready.
type States struct{ m sync.Map }

// Changed records state for key and reports whether it differs from the
// state last recorded (true for a key not seen).
func (s *States) Changed(key any, state string) bool {
	prev, ok := s.m.Swap(key, state)
	return !ok || prev.(string) != state
}

// Clear forgets key and reports whether a state was recorded for it.
func (s *States) Clear(key any) bool {
	_, ok := s.m.LoadAndDelete(key)
	return ok
}
