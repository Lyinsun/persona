package assistant

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/todolist"
	"github.com/nwverse/persona/server/internal/i18n"
)

const (
	todoListCacheEntries = 8
	todoListCacheBytes   = 32 << 20 // full notes/review lists can exceed 16 MiB; the byte budget still bounds memory
)

type todoListQuery struct {
	closedLimit, limit  int
	paged               bool
	fields              string
	after               todoPageCursor
	conversation        string
	relatedConversation string
	waitingKind         string
	language            i18n.Lang
}

func observeTodoListInput[Value any](ctx context.Context, observed Value, read func(context.Context) Value) {
	todolist.ObserveInput(ctx, observed, read)
}

func rejectTodoListCache(ctx context.Context) { todolist.RejectInput(ctx) }

func (s *Service) observeTodoDirectionAliases(ctx context.Context, rows []listedTodo) {
	if _, ok := todolist.InputsFromContext(ctx); !ok {
		return
	}
	aliases := make(map[string]string)
	for _, row := range rows {
		if row.directionStored || row.DirectionID != "" || row.Supervision == nil {
			continue
		}
		if machine, _, ok := parseLeaderRef(row.Supervision.Supervisor); ok {
			aliases[machine] = s.canonical(machine)
		}
	}
	if len(aliases) != 0 {
		observeTodoListInput(ctx, aliases, func(context.Context) map[string]string {
			current := make(map[string]string, len(aliases))
			for machine := range aliases {
				current[machine] = s.canonical(machine)
			}
			return current
		})
	}
}

type todoListReply struct {
	version todolist.Version
	inputs  *todolist.Inputs
	status  int
	header  http.Header
	body    []byte
}

type todoListCapture struct {
	parent http.ResponseWriter
	header http.Header
	status int
	body   bytes.Buffer
}

func (capture *todoListCapture) Header() http.Header         { return capture.header }
func (capture *todoListCapture) Unwrap() http.ResponseWriter { return capture.parent }
func (capture *todoListCapture) WriteHeader(status int)      { capture.status = status }
func (capture *todoListCapture) Write(body []byte) (int, error) {
	return capture.body.Write(body)
}

type todoListResponseCache struct {
	mu      sync.Mutex
	entries map[todoListQuery]*todoListReply
	order   []todoListQuery
	size    int
	active  map[todoListQuery]chan struct{}
	stats   todolist.CacheStats
}

func (cache *todoListResponseCache) begin(ctx context.Context, key todoListQuery) (*todoListReply, func(*todoListReply)) {
	for ctx.Err() == nil {
		cache.mu.Lock()
		if ready := cache.active[key]; ready != nil {
			cache.mu.Unlock()
			select {
			case <-ready:
			case <-ctx.Done():
			}
			continue
		}
		if cache.active == nil {
			cache.active = make(map[todoListQuery]chan struct{})
		}
		ready := make(chan struct{})
		cache.active[key] = ready
		entry := cache.entries[key]
		cache.mu.Unlock()
		return entry, func(reply *todoListReply) {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			if reply != entry {
				cache.replace(key, reply)
			}
			delete(cache.active, key)
			close(ready)
		}
	}
	return nil, nil
}

func (cache *todoListResponseCache) replace(key todoListQuery, reply *todoListReply) {
	if previous := cache.entries[key]; previous != nil {
		for index, item := range cache.order {
			if item == key {
				copy(cache.order[index:], cache.order[index+1:])
				cache.order = cache.order[:len(cache.order)-1]
				break
			}
		}
		cache.size -= len(previous.body)
		delete(cache.entries, key)
	}
	if reply == nil {
		return
	}
	for len(cache.order) >= todoListCacheEntries || cache.size+len(reply.body) > todoListCacheBytes {
		oldest := cache.order[0]
		cache.order = cache.order[1:]
		cache.size -= len(cache.entries[oldest].body)
		delete(cache.entries, oldest)
		cache.stats.Evict()
	}
	if cache.entries == nil {
		cache.entries = make(map[todoListQuery]*todoListReply)
	}
	cache.entries[key] = reply
	cache.order = append(cache.order, key)
	cache.size += len(reply.body)
}

func (s *Service) todoListVersion(ctx context.Context, store todolist.SourceStore) (todolist.Version, error) {
	revision := s.trevision.listRevision()
	view := s.todoViewGen()
	storeVersion, err := store.TodoListSourceVersion(ctx)
	return todolist.NewVersion(revision.rows, revision.categories, view, storeVersion), err
}

// cachedTodoListCurrent returns the first guard that prevents reuse. Its order is the
// original cache decision order: absence and the cheap in-process versions, the projection
// deadline and checks, then the source-version read and its final stability checks.
//
// The result is a fixed todolist label, never the version, query or error. In particular,
// cold means no entry at lookup: the cache keeps no evicted query tombstone, so evictions
// are counted separately instead of being attributed to a later request whose key is gone.

func (s *Service) cachedTodoListCurrent(ctx context.Context, store todolist.SourceStore, cached *todoListReply) string {
	var cachedVersion todolist.Version
	if cached != nil {
		cachedVersion = cached.version
	}
	revision := s.trevision.listRevision()
	latest := todolist.NewVersion(revision.rows, revision.categories, s.todoViewGen(), "")
	if reason := todolist.CheapVersionReason(cached != nil, cachedVersion, latest); reason != "" {
		return reason
	}
	if !cached.inputs.CurrentAt(s.todoViewNow()) {
		return todolist.LookupDeadline
	}
	if reason := cached.inputs.InvalidReason(ctx); reason != "" {
		return reason
	}
	current, err := s.todoListVersion(ctx, store)
	revision = s.trevision.listRevision()
	latest = todolist.NewVersion(revision.rows, revision.categories, s.todoViewGen(), "")
	if reason := todolist.CurrentLookupReason(err != nil, cached.version, current, latest, ctx.Err() == nil,
		cached.inputs.CurrentAt(s.todoViewNow())); reason != "" {
		return reason
	}
	return todolist.LookupHit
}

func (s *Service) serveCachedTodoList(w http.ResponseWriter, r *http.Request, key todoListQuery, build func(http.ResponseWriter, context.Context)) {
	ctx := r.Context()
	store, versioned := s.store().(todolist.SourceStore)
	cache := &s.todoListResponses
	_, extensionScoped := ctx.Value(extensionReaderKey{}).(extensionGrant)
	if skip := todolist.CacheSkipReason(r.Header.Get(RoleHeader), extensionScoped, versioned); skip != "" {
		build(w, ctx)
		if line := cache.stats.RecordSkip(time.Now(), skip); line != "" {
			s.logf("%s", line)
		}
		return
	}
	key.language = i18n.From(ctx)
	cached, finish := cache.begin(ctx, key)
	if finish == nil {
		return
	}
	var lookupReason, storeReason string
	var keep, response *todoListReply
	defer func() {
		if finish != nil {
			finish(keep)
		}
		line := cache.stats.Record(time.Now(), lookupReason, storeReason)
		if line != "" {
			s.logf("%s", line)
		}
		if response != nil {
			todolist.WriteResponse(w, r, response.header, response.status, response.body)
		}
	}()
	lookupReason = s.cachedTodoListCurrent(ctx, store, cached)
	if lookupReason == todolist.LookupHit {
		storeReason = todolist.StoreReused
		keep, response = cached, cached
		return
	}
	version, err := s.todoListVersion(ctx, store)
	if err != nil {
		storeReason = todolist.StoreError
		finish(nil)
		finish = nil
		build(w, ctx)
		return
	}
	inputs := todolist.NewInputs(false)
	capture := &todoListCapture{parent: w, header: make(http.Header)}
	build(capture, todolist.WithInputs(ctx, inputs))
	reply := &todoListReply{version: version, inputs: inputs, status: capture.status, header: capture.header, body: capture.body.Bytes()}
	storeReason = todolist.ReplyStoreReason(reply.status, len(reply.body), todoListCacheBytes, inputs.Incomplete(), ctx.Err() != nil)
	if storeReason == "" {
		after, afterErr := s.todoListVersion(ctx, store)
		storeReason = todolist.BuildStoreReason(afterErr != nil, afterErr == nil && version == after, inputs.CurrentAt(s.todoViewNow()))
	}
	if storeReason == todolist.StoreKept {
		if !key.paged {
			reply.header.Set("ETag", todolist.ETag(reply.body))
		}
		keep = reply
	}
	response = reply
}
