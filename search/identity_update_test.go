package search

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	comatproto "github.com/bluesky-social/indigo/api/atproto"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"

	es "github.com/opensearch-project/opensearch-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// fakeDirectory stands in for the identity directory. Every LookupDID waits
// for delay first, the way a slow PLC directory or handle domain would.
type fakeDirectory struct {
	delay  time.Duration
	handle syntax.Handle

	mu      sync.Mutex
	lookups map[syntax.DID]int
	purges  map[syntax.DID]int
}

func newFakeDirectory(delay time.Duration) *fakeDirectory {
	return &fakeDirectory{
		delay:   delay,
		handle:  syntax.Handle("alice.example.com"),
		lookups: map[syntax.DID]int{},
		purges:  map[syntax.DID]int{},
	}
}

func (d *fakeDirectory) LookupDID(ctx context.Context, did syntax.DID) (*identity.Identity, error) {
	d.mu.Lock()
	d.lookups[did]++
	d.mu.Unlock()
	select {
	case <-time.After(d.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &identity.Identity{DID: did, Handle: d.handle}, nil
}

func (d *fakeDirectory) LookupHandle(ctx context.Context, h syntax.Handle) (*identity.Identity, error) {
	return nil, errors.New("not used by these tests")
}

func (d *fakeDirectory) Lookup(ctx context.Context, atid syntax.AtIdentifier) (*identity.Identity, error) {
	return nil, errors.New("not used by these tests")
}

func (d *fakeDirectory) Purge(ctx context.Context, atid syntax.AtIdentifier) error {
	did, err := atid.AsDID()
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.purges[did]++
	d.mu.Unlock()
	return nil
}

func (d *fakeDirectory) counts(did syntax.DID) (lookups, purges int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lookups[did], d.purges[did]
}

// fakeOpenSearch answers profile handle updates (POST /<index>/_update/<id>)
// with status, and records the handle each update set.
type fakeOpenSearch struct {
	srv    *httptest.Server
	status int

	mu      sync.Mutex
	updates map[string]string // document ID -> handle
}

func newFakeOpenSearch(t *testing.T, status int) *fakeOpenSearch {
	f := &fakeOpenSearch{status: status, updates: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if r.Method != http.MethodPost || len(parts) != 3 || parts[1] != "_update" {
			http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusBadRequest)
			return
		}
		var body struct {
			Script struct {
				Params struct {
					Handle string `json:"handle"`
				} `json:"params"`
			} `json:"script"`
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		w.WriteHeader(f.status)
		switch f.status {
		case http.StatusOK:
			f.mu.Lock()
			f.updates[parts[2]] = body.Script.Params.Handle
			f.mu.Unlock()
			io.WriteString(w, `{"result":"updated"}`)
		case http.StatusNotFound:
			io.WriteString(w, `{"error":{"root_cause":[{"type":"document_missing_exception","reason":"[`+parts[2]+`]: document missing"}],"type":"document_missing_exception","reason":"[`+parts[2]+`]: document missing"},"status":404}`)
		default:
			io.WriteString(w, `{"error":{"type":"internal_error"},"status":500}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenSearch) handleSet(did syntax.DID) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.updates[did.String()]
	return h, ok
}

// newIdentityTestIndexer builds the parts of an Indexer that identity events
// use, without the database or the firehose connection, and starts the
// identity workers the way RunIndexer does.
func newIdentityTestIndexer(t *testing.T, dir identity.Directory, os *fakeOpenSearch) *Indexer {
	idx := newIdentityTestIndexerWithoutWorkers(t, dir, os, identityQueueCapacity)
	idx.startIdentityUpdaters(t.Context(), identityUpdateWorkers)
	return idx
}

func newIdentityTestIndexerWithoutWorkers(t *testing.T, dir identity.Directory, os *fakeOpenSearch, queueCapacity int) *Indexer {
	escli, err := es.NewClient(es.Config{Addresses: []string{os.srv.URL}})
	require.NoError(t, err)
	idx := &Indexer{
		escli:         escli,
		profileIndex:  "palomar_profile",
		dir:           dir,
		logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		indexLimiter:  rate.NewLimiter(rate.Inf, 1),
		identityQueue: newIdentityQueue(queueCapacity),
	}
	return idx
}

func identityEvent(did syntax.DID, seq int64) *comatproto.SyncSubscribeRepos_Identity {
	return &comatproto.SyncSubscribeRepos_Identity{Did: did.String(), Seq: seq, Time: "2026-11-07T20:53:00Z"}
}

// The bug behind INF-129: the firehose reader hands identity events to the
// same 32 workers that index posts, and the handler resolved the account over
// the network (PLC directory, then the handle's domain, with a 15 s timeout)
// before it returned. A burst of identity events for slow handles therefore
// stopped Palomar reading, and the relay dropped it as a slow consumer. The
// handler must hand the account off and return at once.
func TestIdentityEventDoesNotWaitForLookup(t *testing.T) {
	dir := newFakeDirectory(2 * time.Second)
	idx := newIdentityTestIndexer(t, dir, newFakeOpenSearch(t, http.StatusOK))

	start := time.Now()
	for i, did := range []syntax.DID{"did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", "did:plc:bbbbbbbbbbbbbbbbbbbbbbbb", "did:plc:cccccccccccccccccccccccc"} {
		require.NoError(t, idx.handleIdentityEvent(identityEvent(did, int64(i+1))))
	}
	assert.Less(t, time.Since(start), 200*time.Millisecond,
		"handling identity events must not wait for identity lookups")
}

// Each identity event refreshes the account's handle in the profile index
// with one fresh lookup. The handler used to look the account up, then purge
// the cache and look it up again.
func TestIdentityEventUpdatesHandleWithOneLookup(t *testing.T) {
	dir := newFakeDirectory(0)
	os := newFakeOpenSearch(t, http.StatusOK)
	idx := newIdentityTestIndexer(t, dir, os)
	did := syntax.DID("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa")

	require.NoError(t, idx.handleIdentityEvent(identityEvent(did, 1)))

	require.Eventually(t, func() bool { _, ok := os.handleSet(did); return ok }, 5*time.Second, 10*time.Millisecond,
		"the profile's handle is never updated")
	h, _ := os.handleSet(did)
	assert.Equal(t, "alice.example.com", h)
	lookups, purges := dir.counts(did)
	assert.Equal(t, 1, purges, "the cached identity must be dropped so the lookup is fresh")
	assert.Equal(t, 1, lookups, "one lookup per identity event")
}

// An account whose profile was never indexed has no document to update.
// OpenSearch answers 404 document_missing_exception; that is not a failure.
func TestUpdateUserHandleWithoutProfileIsNotAnError(t *testing.T) {
	did := syntax.DID("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa")

	idx := newIdentityTestIndexer(t, newFakeDirectory(0), newFakeOpenSearch(t, http.StatusNotFound))
	assert.NoError(t, idx.updateUserHandle(context.Background(), did))

	idx = newIdentityTestIndexer(t, newFakeDirectory(0), newFakeOpenSearch(t, http.StatusInternalServerError))
	assert.Error(t, idx.updateUserHandle(context.Background(), did), "other OpenSearch errors still count")
}

// The queue holds each account once, never blocks the firehose reader, and
// drops events only when it is full.
func TestIdentityQueueCoalescesAndDrops(t *testing.T) {
	a := syntax.DID("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa")
	b := syntax.DID("did:plc:bbbbbbbbbbbbbbbbbbbbbbbb")
	c := syntax.DID("did:plc:cccccccccccccccccccccccc")
	q := newIdentityQueue(2)

	assert.Equal(t, identityQueued, q.add(a))
	assert.Equal(t, identityCoalesced, q.add(a), "an account already waiting is not queued twice")
	assert.Equal(t, identityQueued, q.add(b))
	assert.Equal(t, identityDropped, q.add(c), "a full queue drops instead of blocking")
	assert.Equal(t, 2, q.len())

	got, ok := q.next(context.Background())
	require.True(t, ok)
	assert.Equal(t, a, got, "accounts come out in arrival order")
	assert.Equal(t, identityQueued, q.add(a), "an event during the refresh queues the account again")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	q = newIdentityQueue(1)
	_, ok = q.next(ctx)
	assert.False(t, ok, "next returns once the context is done")
}

// A full queue must not stop the handler either: it drops and returns.
func TestIdentityEventWithFullQueueDoesNotBlock(t *testing.T) {
	dir := newFakeDirectory(time.Hour)
	// No workers, so the one slot stays taken.
	idx := newIdentityTestIndexerWithoutWorkers(t, dir, newFakeOpenSearch(t, http.StatusOK), 1)

	start := time.Now()
	require.NoError(t, idx.handleIdentityEvent(identityEvent("did:plc:aaaaaaaaaaaaaaaaaaaaaaaa", 1)))
	require.NoError(t, idx.handleIdentityEvent(identityEvent("did:plc:bbbbbbbbbbbbbbbbbbbbbbbb", 2)))
	require.NoError(t, idx.handleIdentityEvent(identityEvent("not-a-did", 3)))
	assert.Less(t, time.Since(start), 200*time.Millisecond)
	assert.Equal(t, int64(1), idx.identityQueue.dropped.Load())
}
