package logx

import (
	"container/list"
	"sync"
)

// maxStates bounds how many keys one States tracker retains in memory so
// process-global instances keyed by dynamic entity IDs cannot grow unboundedly
// across process lifetime.
const maxStates = 4096

type stateEntry struct {
	key   any
	state string
}

// States remembers the state each key last logged, so a condition that
// holds logs once and again only when it changes. The zero value is ready.
// Entries are bounded with LRU eviction so steady-state keys stay resident
// while abandoned dynamic keys cannot leak memory.
type States struct {
	mu    sync.Mutex
	m     map[any]*list.Element
	order list.List
}

// Changed records state for key and reports whether it differs from the
// state last recorded (true for a key not seen).
func (s *States) Changed(key any, state string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if el, ok := s.m[key]; ok {
		s.order.MoveToFront(el)
		e := el.Value.(*stateEntry)
		changed := e.state != state
		e.state = state
		return changed
	}
	if s.m == nil {
		s.m = make(map[any]*list.Element)
	}
	for len(s.m) >= maxStates {
		back := s.order.Back()
		if back == nil {
			break
		}
		s.order.Remove(back)
		delete(s.m, back.Value.(*stateEntry).key)
	}
	el := s.order.PushFront(&stateEntry{key: key, state: state})
	s.m[key] = el
	return true
}

// Clear forgets key and reports whether a state was recorded for it.
func (s *States) Clear(key any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	el, ok := s.m[key]
	if !ok {
		return false
	}
	s.order.Remove(el)
	delete(s.m, key)
	return true
}
