package tools

import (
	"cmp"
	"container/list"
	"context"
	"sync"
	"time"
)

// ------------------------------------------------------------------- Cache

// Cache keeps values for a while, such as pages that were read. When it is
// full, what was not used for the longest time goes first. It is only in
// memory, and safe to use from many calls at once.
type Cache[Value any] struct {
	maxBytes int
	size     func(Value) int

	mutex   sync.Mutex
	entries map[string]*list.Element
	order   list.List // of *cached, the last used first
	used    int
}

type cached[Value any] struct {
	key       string
	value     Value
	size      int
	storedAt  time.Time
	expiresAt time.Time
}

// NewCache makes a cache that holds up to maxBytes, with size telling about
// how many bytes a value takes.
func NewCache[Value any](maxBytes int, size func(Value) int) *Cache[Value] {
	return &Cache[Value]{maxBytes: maxBytes, size: size, entries: map[string]*list.Element{}}
}

// Get returns a value and its age. A command should tell the model the age
// when the thing itself may have changed since.
func (cache *Cache[Value]) Get(key string) (value Value, age time.Duration, isFound bool) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	element, isKept := cache.entries[key]

	if !isKept {
		return value, 0, false
	}

	entry := element.Value.(*cached[Value])
	now := time.Now()

	if !now.Before(entry.expiresAt) {
		cache.remove(element)
		return value, 0, false
	}

	cache.order.MoveToFront(element)

	return entry.value, now.Sub(entry.storedAt), true
}

// Put keeps a value for a lifetime. One larger than the cache is not kept,
// and an older one with that key is gone all the same.
func (cache *Cache[Value]) Put(key string, value Value, lifetime time.Duration) {
	size := len(key) + cache.size(value)

	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	if element, isKept := cache.entries[key]; isKept {
		cache.remove(element)
	}

	if size > cache.maxBytes {
		return
	}

	now := time.Now()

	// What has expired goes first, as nobody can use it any more.
	if cache.used+size > cache.maxBytes {
		for element := cache.order.Front(); element != nil; {
			next := element.Next()

			if !now.Before(element.Value.(*cached[Value]).expiresAt) {
				cache.remove(element)
			}

			element = next
		}
	}

	for cache.used+size > cache.maxBytes {
		cache.remove(cache.order.Back())
	}

	cache.used += size
	cache.entries[key] = cache.order.PushFront(&cached[Value]{key: key, value: value, size: size, storedAt: now, expiresAt: now.Add(lifetime)})
}

// Remove drops a value, such as when the model asks for a fresh one.
func (cache *Cache[Value]) Remove(key string) {
	cache.mutex.Lock()
	defer cache.mutex.Unlock()

	if element, isKept := cache.entries[key]; isKept {
		cache.remove(element)
	}
}

func (cache *Cache[Value]) remove(element *list.Element) {
	entry := cache.order.Remove(element).(*cached[Value])
	cache.used -= entry.size
	delete(cache.entries, entry.key)
}

// --------------------------------------------------------------- On demand

const defaultIdleTime = 5 * time.Minute

// ErrClosed is the error for using a resource after Close.
var ErrClosed error = &Problem{What: "this was stopped and cannot be used any more", Next: "Do without it, and tell the user"}

// OnDemand is a slow resource, such as a browser or a language server. It
// starts on first use, is shared by the calls, and stops when it was not used
// for a while, to give its memory back. Set the fields before the first use.
type OnDemand[Resource any] struct {
	// Start starts it. The context is that of the call that needs it first,
	// so it may end the starting but must not end the resource.
	Start func(ctx context.Context) (Resource, error)

	// Stop is called once for each one started, also when it is not alive.
	Stop func(Resource)

	// IsAlive tells, before each use, whether it still works; optional. If
	// not, a new one is started.
	IsAlive func(Resource) bool

	IdleTime   time.Duration // 5 minutes if 0
	OneAtATime bool          // calls wait for each other

	prepare sync.Once
	turn    chan struct{} // held by the one that uses it, with OneAtATime
	lock    chan struct{} // held to read or change what is below, and while starting and stopping

	current  *shared[Resource]
	isClosed bool
}

type shared[Resource any] struct {
	resource  Resource
	users     int
	uses      int // so far
	idle      *time.Timer
	isRetired bool // to be stopped by its last user
}

// Use calls work with the resource, and starts it if needed. Do not keep the
// resource after work returns.
func (onDemand *OnDemand[Resource]) Use(ctx context.Context, work func(Resource) error) error {
	onDemand.prepareOnce()

	if onDemand.OneAtATime {
		if err := take(ctx, onDemand.turn); err != nil {
			return err
		}

		defer func() { <-onDemand.turn }()
	}

	used, err := onDemand.join(ctx)

	if err != nil {
		return err
	}

	defer onDemand.leave(used)

	return work(used.resource)
}

// Close refuses further use and stops the resource. While calls still use it,
// Close does not wait, and the last of them stops it.
func (onDemand *OnDemand[Resource]) Close() {
	onDemand.prepareOnce()
	onDemand.lock <- struct{}{}
	defer onDemand.unlock()

	onDemand.isClosed = true
	onDemand.retire()
}

func (onDemand *OnDemand[Resource]) prepareOnce() {
	onDemand.prepare.Do(func() {
		onDemand.turn = make(chan struct{}, 1)
		onDemand.lock = make(chan struct{}, 1)
	})
}

// take waits for a turn, unless the call ends first.
func take(ctx context.Context, turn chan struct{}) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	select {
	case turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (onDemand *OnDemand[Resource]) unlock() { <-onDemand.lock }

func (onDemand *OnDemand[Resource]) join(ctx context.Context) (*shared[Resource], error) {
	if err := take(ctx, onDemand.lock); err != nil {
		return nil, err
	}

	defer onDemand.unlock()

	if onDemand.isClosed {
		return nil, ErrClosed
	}

	if onDemand.current != nil && onDemand.IsAlive != nil && !onDemand.IsAlive(onDemand.current.resource) {
		onDemand.retire()
	}

	if onDemand.current == nil {
		resource, err := onDemand.Start(ctx)

		if err != nil {
			return nil, err
		}

		onDemand.current = &shared[Resource]{resource: resource}
	}

	used := onDemand.current
	used.users++
	used.uses++

	if used.idle != nil {
		used.idle.Stop()
	}

	return used, nil
}

func (onDemand *OnDemand[Resource]) leave(used *shared[Resource]) {
	onDemand.lock <- struct{}{}
	defer onDemand.unlock()

	used.users--

	if used.users > 0 {
		return
	}

	if used.isRetired {
		onDemand.Stop(used.resource)
		return
	}

	uses := used.uses
	used.idle = time.AfterFunc(cmp.Or(onDemand.IdleTime, defaultIdleTime), func() {
		onDemand.lock <- struct{}{}
		defer onDemand.unlock()

		// It may have been used or stopped while this waited.
		if onDemand.current == used && used.uses == uses {
			onDemand.retire()
		}
	})
}

// retire gives the current resource up, and stops it if nobody uses it.
func (onDemand *OnDemand[Resource]) retire() {
	old := onDemand.current
	onDemand.current = nil

	if old == nil {
		return
	}

	old.isRetired = true

	if old.idle != nil {
		old.idle.Stop()
	}

	if old.users == 0 {
		onDemand.Stop(old.resource)
	}
}
