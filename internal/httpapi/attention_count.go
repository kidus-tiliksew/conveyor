package httpapi

// The workspace attention-count cache the pending-proposals badge reads
// (req-operator-next-action AC-2.7; component-next-action, One attention
// definition).

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// attentionCountReuse bounds how long a counted workspace total is served:
// a badge may lag a change by at most this long, and the count is never
// counted twice inside the window (req-operator-next-action AC-2.7).
const attentionCountReuse = 5 * time.Second

type attentionCountEntry struct {
	count int
	at    time.Time
}

// attentionCountCache serves one workspace's attention count for
// attentionCountReuse. It is keyed by workspace, so one workspace's change
// never evicts another's, and it is invalidated by the daemon's own change
// notices: a notice for a workspace drops that workspace's entry, so the
// next read counts again rather than waiting out the window. A dropped
// notice costs at most attentionCountReuse, the notice channels hold one
// notice and are drained non-blockingly on the read path
// (component-persistence, Change notices; DEC-99(1)).
//
// Concurrent misses for one workspace share one count: the first caller
// counts and the others wait for its answer. A notice for the workspace
// advances its generation, so a count or a Board seed that began before the
// notice is answered but never stored, and a later miss starts its own count.
type attentionCountCache struct {
	mu      sync.Mutex
	entries map[string]attentionCountEntry
	// clock replaces time.Now in tests; nil selects time.Now.
	clock   func() time.Time
	notices []*changes.Subscription
	// generations count the notices of each workspace, and everyGeneration
	// counts the notices that name no workspace. Their sum changes with
	// every notice that can change the workspace's count.
	generations     map[string]uint64
	everyGeneration uint64
	flights         map[string]*attentionCountFlight
}

// attentionCountFlight is one running count. done closes after count and err
// are set.
type attentionCountFlight struct {
	done       chan struct{}
	count      int
	err        error
	started    time.Time
	generation uint64
}

// subscribe starts listening for the notices that can change a count: a
// recorded task event, a claimable or rescheduled job, and a moved deadline.
func (c *attentionCountCache) subscribe(hub *changes.Hub) {
	if hub == nil {
		return
	}
	for _, kind := range []changes.Kind{changes.Task, changes.Job, changes.Deadline} {
		c.notices = append(c.notices, hub.SubscribeAll(kind))
	}
}

// drain drops the entries the delivered notices name. It never blocks: the
// read path calls it before every lookup, so a stale entry cannot outlive
// the notice that named it.
func (c *attentionCountCache) drain() {
	if len(c.notices) == 0 {
		return
	}
	var delivered []changes.Notice
	for _, subscription := range c.notices {
	drain:
		for {
			select {
			case notice := <-subscription.C():
				delivered = append(delivered, notice)
			default:
				break drain
			}
		}
	}
	if len(delivered) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, notice := range delivered {
		if notice.Workspace == "" {
			c.entries, c.flights = nil, nil
			c.everyGeneration++
			continue
		}
		delete(c.entries, notice.Workspace)
		delete(c.flights, notice.Workspace)
		if c.generations == nil {
			c.generations = map[string]uint64{}
		}
		c.generations[notice.Workspace]++
	}
}

// generationLocked is the workspace's notice generation. The caller holds
// the mutex.
func (c *attentionCountCache) generationLocked(workspace string) uint64 {
	return c.everyGeneration + c.generations[workspace]
}

// begin drains the delivered notices and returns the instant and generation
// a count of the workspace starts from.
func (c *attentionCountCache) begin(workspace string) (time.Time, uint64) {
	c.drain()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now(), c.generationLocked(workspace)
}

// seed stores a count that another read worked out from the state at
// started, when no notice for the workspace arrived since generation and no
// newer count is stored.
func (c *attentionCountCache) seed(workspace string, count int, started time.Time, generation uint64) {
	c.drain()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generationLocked(workspace) != generation {
		return
	}
	if entry, ok := c.entries[workspace]; ok && !entry.at.Before(started) {
		return
	}
	c.storeLocked(workspace, count, started)
}

// acquire answers from a fresh cached count, or else joins the workspace's
// running count, or else starts one. It decides under one hold of the mutex,
// so a count that finishes between a miss and a join is never run twice.
// leader is true when the caller started the count and must finish it.
func (c *attentionCountCache) acquire(workspace string) (count int, cached bool, flight *attentionCountFlight, leader bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if count, ok := c.getLocked(workspace); ok {
		return count, true, nil, false
	}
	if flight := c.flights[workspace]; flight != nil {
		return 0, false, flight, false
	}
	flight = &attentionCountFlight{done: make(chan struct{}), started: c.now(), generation: c.generationLocked(workspace)}
	if c.flights == nil {
		c.flights = map[string]*attentionCountFlight{}
	}
	c.flights[workspace] = flight
	return 0, false, flight, true
}

// finish answers the flight's waiters and stores its count when it succeeded
// and no notice for the workspace arrived while it ran.
func (c *attentionCountCache) finish(workspace string, flight *attentionCountFlight, count int, err error) {
	c.drain()
	c.mu.Lock()
	defer close(flight.done)
	defer c.mu.Unlock()
	flight.count, flight.err = count, err
	if c.flights[workspace] == flight {
		delete(c.flights, workspace)
	}
	if err != nil || c.generationLocked(workspace) != flight.generation {
		return
	}
	if entry, ok := c.entries[workspace]; ok && !entry.at.Before(flight.started) {
		return
	}
	c.storeLocked(workspace, count, flight.started)
}

func (c *attentionCountCache) now() time.Time {
	if c.clock != nil {
		return c.clock()
	}
	return time.Now()
}

// get returns the workspace's cached count when it is younger than
// attentionCountReuse.
func (c *attentionCountCache) get(workspace string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getLocked(workspace)
}

// getLocked is get for a caller that holds the mutex.
func (c *attentionCountCache) getLocked(workspace string) (int, bool) {
	entry, ok := c.entries[workspace]
	if !ok || c.now().Sub(entry.at) >= attentionCountReuse {
		return 0, false
	}
	return entry.count, true
}

func (c *attentionCountCache) storeLocked(workspace string, count int, at time.Time) {
	if c.entries == nil {
		c.entries = map[string]attentionCountEntry{}
	}
	c.entries[workspace] = attentionCountEntry{count: count, at: at}
}

// attentionCount is the workspace's task attention count, served from the
// cache when a recent count is fresh. Concurrent misses share one count. A
// failed count is never cached.
func (s *Server) attentionCount(ctx context.Context) (int, error) {
	if s.attention == nil {
		return s.Store.CountOperatorAttention(ctx)
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	for {
		s.attention.drain()
		count, cached, flight, leader := s.attention.acquire(workspace)
		if cached {
			return count, nil
		}
		if leader {
			count, err := s.Store.CountOperatorAttention(ctx)
			s.attention.finish(workspace, flight, count, err)
			return count, err
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-flight.done:
		}
		// The leader's own request ended its count. This caller is still
		// live, so it asks again.
		if flight.err != nil && (errors.Is(flight.err, context.Canceled) || errors.Is(flight.err, context.DeadlineExceeded)) && ctx.Err() == nil {
			continue
		}
		return flight.count, flight.err
	}
}
