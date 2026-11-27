package search

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// Identity events (a handle change, or a host re-announcing its accounts) mean
// the account's handle in the profile index may be stale. Refreshing it needs
// a fresh identity lookup over the network: the PLC directory, shared with the
// rest of the indexer under one rate limit, and the handle's own domain, which
// can take until the HTTP timeout to answer. So the firehose reader only
// queues the account, and a few workers of their own do the lookups. A burst
// of thousands of identity events then delays handle updates instead of
// stopping Palomar reading the firehose (INF-129).
const (
	// Accounts waiting for a handle refresh. 50,000 holds the largest burst
	// seen (3,287 accounts re-announced in one minute) many times over.
	identityQueueCapacity = 50_000
	// Workers doing the lookups. Few, so they take only a small share of the
	// PLC rate limit that indexing shares with them.
	identityUpdateWorkers = 8
	// Upper bound for one refresh, so a lookup that never answers can't hold
	// a worker forever.
	identityUpdateTimeout = time.Minute
)

// identityQueue holds each account at most once, in arrival order.
type identityQueue struct {
	mu      sync.Mutex
	pending map[syntax.DID]struct{}
	ch      chan syntax.DID
	dropped atomic.Int64
}

type identityQueueResult int

const (
	identityQueued identityQueueResult = iota
	// The account was already waiting; its refresh will see this change too.
	identityCoalesced
	// The queue was full and the event was dropped.
	identityDropped
)

func newIdentityQueue(capacity int) *identityQueue {
	return &identityQueue{
		pending: make(map[syntax.DID]struct{}),
		ch:      make(chan syntax.DID, capacity),
	}
}

// add never blocks.
func (q *identityQueue) add(did syntax.DID) identityQueueResult {
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.pending[did]; ok {
		return identityCoalesced
	}
	select {
	case q.ch <- did:
		q.pending[did] = struct{}{}
		return identityQueued
	default:
		return identityDropped
	}
}

// next waits for the next account, or returns false once ctx is done. The
// account stops counting as waiting as soon as it is taken, so an identity
// event that arrives during its refresh queues it again.
func (q *identityQueue) next(ctx context.Context) (syntax.DID, bool) {
	select {
	case did := <-q.ch:
		q.mu.Lock()
		delete(q.pending, did)
		q.mu.Unlock()
		return did, true
	case <-ctx.Done():
		return "", false
	}
}

func (q *identityQueue) len() int {
	return len(q.ch)
}

// handleIdentityEvent is the firehose callback for #identity events. It only
// queues the account; startIdentityUpdaters does the work.
func (idx *Indexer) handleIdentityEvent(evt *comatproto.SyncSubscribeRepos_Identity) error {
	did, err := syntax.ParseDID(evt.Did)
	if err != nil {
		identityEvents.WithLabelValues("invalid").Inc()
		idx.logger.Error("bad DID in RepoIdentity event", "did", evt.Did, "seq", evt.Seq, "err", err)
		return nil
	}

	switch idx.identityQueue.add(did) {
	case identityQueued:
		identityEvents.WithLabelValues("queued").Inc()
	case identityCoalesced:
		identityEvents.WithLabelValues("coalesced").Inc()
	case identityDropped:
		identityEvents.WithLabelValues("dropped").Inc()
		// Log the first drop and then one in a thousand, not every one.
		if n := idx.identityQueue.dropped.Add(1); n == 1 || n%1000 == 0 {
			idx.logger.Warn("identity update queue full, dropping identity events", "did", did, "seq", evt.Seq, "dropped_so_far", n)
		}
	}
	identityQueueLength.Set(float64(idx.identityQueue.len()))
	return nil
}

// startIdentityUpdaters starts the workers that refresh queued accounts'
// handles. They stop when ctx is done.
func (idx *Indexer) startIdentityUpdaters(ctx context.Context, workers int) {
	for range workers {
		go func() {
			for {
				did, ok := idx.identityQueue.next(ctx)
				if !ok {
					return
				}
				identityQueueLength.Set(float64(idx.identityQueue.len()))

				uctx, cancel := context.WithTimeout(ctx, identityUpdateTimeout)
				err := idx.updateUserHandle(uctx, did)
				cancel()
				if err != nil {
					identityUpdatesFailed.Inc()
					idx.logger.Error("failed to update user handle", "did", did, "err", err)
				}
			}
		}()
	}
}
