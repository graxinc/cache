package cache

import (
	"iter"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/graxinc/cache/maps"
	"github.com/graxinc/cache/policy"
	"github.com/graxinc/errutil"
)

type CacheValue[V any] struct {
	expire uint32 // seconds since expirationEpoch
	size   uint32 // store so it doesn't change before applying to Cache.size.
	v      V
}

type CacheOptions[K, V any] struct {
	Expiration time.Duration // Defaults to forever.
	Evict      func(K, V)    // Might be called concurrently.
	EvictSkip  func(K, V) bool
	// With EvictSkip, a SetS during another evict frees its own size rather than immediately evicting its item.
	EvictSkipSelfEvict bool
	Capacity           int64                              // Defaults to 100.
	RLock              bool                               // Whether to use an RLock when possible. Defaults to false.
	MapCreator         func() maps.Map[K, *CacheValue[V]] // defaults to maps.Sync.
	PolicyCreator      func() policy.Policy[K]            // defaults to policy.NewARC.
}

type locker interface {
	RLock()
	RUnlock()
	TryLock() bool
	Lock()
	Unlock()
}

type mutexLocker struct {
	sync.Mutex
}

func (l *mutexLocker) RLock()   { l.Lock() }
func (l *mutexLocker) RUnlock() { l.Unlock() }

// Concurrent safe.
type Cache[K, V any] struct {
	// immutable
	zero            V
	policyMu        locker
	expiration      uint32
	expirationEpoch time.Time
	evictBool       atomic.Bool
	evict           func(K, V)
	evictSkip       func(K, V) bool // might be nil
	selfEvict       bool
	items           maps.Map[K, *CacheValue[V]]
	policy          policy.Policy[K]

	cap    atomic.Int64
	size   atomic.Int64
	length atomic.Int64

	setImmediateEvicts atomic.Int64
	setSelfEvicts      atomic.Int64
}

func NewCache[K comparable, V any](o CacheOptions[K, V]) *Cache[K, V] {
	if o.Capacity <= 0 {
		o.Capacity = 100
	}
	if o.Evict == nil {
		o.Evict = func(K, V) {}
	}
	var policyMu locker
	if o.RLock {
		policyMu = &sync.RWMutex{}
	} else {
		policyMu = &mutexLocker{}
	}

	var expiration uint32
	if o.Expiration > 0 {
		secs := o.Expiration / time.Second
		if secs > math.MaxUint32 {
			expiration = 0 // forever
		} else {
			expiration = max(1, uint32(secs))
		}
	}

	if o.MapCreator == nil {
		o.MapCreator = func() maps.Map[K, *CacheValue[V]] { return &maps.Sync[K, *CacheValue[V]]{} }
	}
	if o.PolicyCreator == nil {
		o.PolicyCreator = func() policy.Policy[K] { return policy.NewARC[K]() }
	}

	c := &Cache[K, V]{
		expiration:      expiration,
		expirationEpoch: time.Now(),
		evict:           o.Evict,
		evictSkip:       o.EvictSkip,
		selfEvict:       o.EvictSkipSelfEvict,
		items:           o.MapCreator(),
		policy:          o.PolicyCreator(),
		policyMu:        policyMu,
	}
	c.cap.Store(o.Capacity)
	return c
}

// Does not Promote.
func (a *Cache[K, V]) Peek(k K) (V, bool) {
	v, ok := a.get(k)
	if !ok {
		return a.zero, false
	}
	return v.v, true
}

func (a *Cache[K, V]) Promote(k K) {
	if a.policyMu.TryLock() {
		defer a.policyMu.Unlock()
		a.policy.Promote(k)
	} // fast path for high contention, that do not promote.
}

// Promotes.
func (a *Cache[K, V]) Get(k K) (_ V, ok bool) {
	v, ok := a.get(k)
	if !ok {
		return a.zero, false
	}

	a.Promote(k)

	return v.v, true
}

// Alias for SetS(k,v,1).
func (a *Cache[K, V]) Set(k K, v V) {
	a.SetS(k, v, 1)
}

// Replaces existing values, which are evicted.
// A min size of 1 will be used. Set item always comes out of evict.
func (a *Cache[K, V]) SetS(k K, v V, size uint32) {
	// items.Add replaces, and we return if exists. That ensures only one
	// caller will get past items.Add until items.Delete (after eviction),
	// keeping the set of keys between policy and items consistent.

	size = max(1, size)

	if a.evictSkip != nil && a.evictsFor(size) {
		a.setImmediateEvicts.Add(1)
		a.evict(k, v)
		return
	}

	av := &CacheValue[V]{expire: a.expire(), size: size, v: v}

	if p, ok := a.items.Add(k, av); ok {
		a.size.Add(int64(size) - int64(p.size)) // remove+add
		a.evict(k, p.v)
		return
	}

	if a.evictSkip == nil {
		a.evicts()
	}

	a.length.Add(1)
	a.size.Add(int64(size))
	a.panicPolicyAdd(k)
}

func (a *Cache[K, V]) Evict() (noSpace bool) {
	_, noSpace = a.evictSingle()
	return noSpace
}

func (a *Cache[K, V]) evictSingle() (freed uint32, noSpace bool) {
	k, ok := a.policyEvict()
	if !ok {
		return 0, true
	}
	v := a.panicDelete(k)

	a.length.Add(-1)
	a.size.Add(-int64(v.size))
	a.evict(k, v.v)
	return v.size, false
}

func (a *Cache[K, V]) evicts() (noSpace bool) {
	if a.evictBool.Swap(true) { // old was true, other already doing
		return a.size.Load() >= a.cap.Load()
	}
	defer a.evictBool.Store(false)

	return a.evictsToCap()
}

// For evictSkip callers, which evict before inserting. With selfEvict, when
// another evict is running, frees at least size itself rather than immediately
// evicting the item, so inserts can't outpace eviction.
func (a *Cache[K, V]) evictsFor(size uint32) (noSpace bool) {
	if !a.selfEvict {
		return a.evicts()
	}
	if !a.evictBool.Swap(true) { // old was false, no other evict loop running so run it here
		defer a.evictBool.Store(false)
		return a.evictsToCap()
	}

	var freed uint32
	for freed < size && a.size.Load() >= a.cap.Load() {
		n, noSpace := a.evictSingle()
		if noSpace {
			return true
		}
		a.setSelfEvicts.Add(1)
		freed += n
	}
	return false
}

func (a *Cache[K, V]) evictsToCap() (noSpace bool) {
	for a.size.Load() >= a.cap.Load() {
		if _, noSpace := a.evictSingle(); noSpace {
			return true
		}
	}
	return false
}

// Results ordered by hot->cold. Will block.
func (a *Cache[K, V]) All() iter.Seq2[K, V] {
	return func(yield func(K, V) bool) {
		a.policyMu.RLock()
		defer a.policyMu.RUnlock()

		for k := range a.policy.Values() {
			v := a.panicGet(k)
			if a.expired(v.expire) {
				continue
			}
			if !yield(k, v.v) {
				return
			}
		}
	}
}

func (a *Cache[K, V]) Len() int {
	return int(a.length.Load())
}

func (a *Cache[K, V]) Size() int64 {
	return a.size.Load()
}

// Evicts all and resets. Does not change capacity. Will block.
func (a *Cache[K, V]) Clear() {
	a.policyMu.Lock()
	defer a.policyMu.Unlock()

	for k := range a.policy.Values() {
		v := a.panicDelete(k)
		a.length.Add(-1)
		a.size.Add(-int64(v.size))
		a.evict(k, v.v)
	}
	a.policy.Clear()
}

func (a *Cache[K, V]) Capacity() int64 {
	return a.cap.Load()
}

func (a *Cache[K, V]) SetCapacity(new int64) (old int64) {
	if new <= 0 {
		new = 1
	}
	return a.cap.Swap(new)
}

func (a *Cache[K, V]) SwapCapacity(old, new int64) (swapped bool) {
	if new <= 0 {
		new = 1
	}
	return a.cap.CompareAndSwap(old, new)
}

// available (+/-) should not consider taken space in cache.
func (a *Cache[K, V]) SetAvailableCapacity(available, max int64) {
	new := a.size.Load() + available
	new = min(new, max)
	a.SetCapacity(new)
}

func (a *Cache[K, V]) Stats() map[string]any {
	a.policyMu.Lock()
	defer a.policyMu.Unlock()

	return map[string]any{
		"policy":             a.policy.Stats(),
		"setImmediateEvicts": a.setImmediateEvicts.Load(), // evictSkip SetS items evicted instead of inserted, including while another evict ran
		"setSelfEvicts":      a.setSelfEvicts.Load(),      // evictions by SetS callers while another evict ran
	}
}

func (a *Cache[K, V]) get(k K) (*CacheValue[V], bool) {
	v, ok := a.items.Get(k)
	if !ok || a.expired(v.expire) {
		return nil, false
	}
	return v, true
}

func (a *Cache[K, V]) panicGet(k K) *CacheValue[V] {
	v, ok := a.items.Get(k)
	if !ok {
		panic(errutil.New(errutil.Tags{"missingValue": k}))
	}
	return v
}

func (a *Cache[K, V]) panicDelete(k K) *CacheValue[V] {
	v, exists := a.items.Delete(k)
	if !exists {
		panic(errutil.New(errutil.Tags{"notInItems": k}))
	}
	return v
}

func (a *Cache[K, V]) policyEvict() (_ K, ok bool) {
	a.policyMu.Lock()
	defer a.policyMu.Unlock()

	if a.evictSkip == nil {
		return a.policy.Evict()
	}

	evictSkip := func(k K) bool {
		v := a.panicGet(k)
		return a.evictSkip(k, v.v)
	}
	return a.policy.EvictSkip(evictSkip)
}

func (a *Cache[K, V]) panicPolicyAdd(k K) {
	a.policyMu.Lock()
	defer a.policyMu.Unlock()

	if !a.policy.Add(k) {
		panic(errutil.New(errutil.Tags{"alreadyInPolicy": k}))
	}
}

func (a *Cache[K, V]) secsAfterExpireEpoch() uint32 {
	return uint32(time.Since(a.expirationEpoch) / time.Second)
}

func (a *Cache[K, V]) expire() uint32 {
	if a.expiration <= 0 {
		return 0
	}
	return a.secsAfterExpireEpoch() + a.expiration
}

func (a *Cache[K, V]) expired(expire uint32) bool {
	if expire == 0 {
		return false
	}
	return a.secsAfterExpireEpoch() >= expire
}
