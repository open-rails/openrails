package ledger

import "context"

// singleflightCache stores cached entries keyed by K and coalesces concurrent
// batch fetches for cold keys. All *Locked methods expect the caller to hold
// the enclosing mutex so cache state stays atomic with sibling metadata.
type singleflightCache[K comparable, V any] struct {
	entries  map[K]*V
	fetching map[K]chan struct{}
}

func newSingleflightCache[K comparable, V any]() singleflightCache[K, V] {
	return singleflightCache[K, V]{
		entries:  map[K]*V{},
		fetching: map[K]chan struct{}{},
	}
}

// singleflightClaim is the partitioning result of claiming a batch of keys
// under lock.
type singleflightClaim[K comparable] struct {
	mine    []K
	wait    []K
	waitChs []chan struct{}
	done    chan struct{}
}

// claimLocked partitions keys into fresh hits (handled via onHit), keys
// already being fetched by another goroutine (wait + waitChs), and cold keys
// claimed by this caller (mine + done). Callers must call releaseLocked with
// the returned mine and done once the fetch finishes.
func (c *singleflightCache[K, V]) claimLocked(
	keys []K,
	isFresh func(K, *V) bool,
	onHit func(K, *V),
) singleflightClaim[K] {
	var claim singleflightClaim[K]
	seenWait := map[chan struct{}]bool{}
	for _, k := range keys {
		if e := c.entries[k]; e != nil && isFresh(k, e) {
			onHit(k, e)
			continue
		}
		if ch := c.fetching[k]; ch != nil {
			claim.wait = append(claim.wait, k)
			if !seenWait[ch] {
				seenWait[ch] = true
				claim.waitChs = append(claim.waitChs, ch)
			}
			continue
		}
		if claim.done == nil {
			claim.done = make(chan struct{})
		}
		c.fetching[k] = claim.done
		claim.mine = append(claim.mine, k)
	}
	return claim
}

// releaseLocked clears the in-flight markers owned by done and unblocks all
// goroutines waiting on done.
func (c *singleflightCache[K, V]) releaseLocked(keys []K, done chan struct{}) {
	if done == nil {
		return
	}
	for _, k := range keys {
		if c.fetching[k] == done {
			delete(c.fetching, k)
		}
	}
	close(done)
}

// waitChannels blocks until every channel in waitChs closes or ctx cancels.
func waitChannels(ctx context.Context, waitChs []chan struct{}) error {
	for _, ch := range waitChs {
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
