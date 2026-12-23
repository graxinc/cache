package cache

import (
	"iter"
	"math"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/graxinc/cache/internal/idle"
	"github.com/graxinc/cache/maps"
	"github.com/graxinc/cache/policy"
	"github.com/graxinc/errutil"
)

type CacheValue[V any] struct {
	expire  uint32 // seconds since expirationEpoch
	size    uint32 // store so it doesn't change before applying to Cache.size.
	touched uint32 // use marker for idle.Shrinker. Guarded by Cache.policyMu.
	v       V
}

type CacheOptions[K, V any] struct {
	Expiration time.Duration // Defaults to forever.
	Evict      func(K, V)    // Might be called concurrently.
	// Items it returns true for are not evicted. A SetS makes room before inserting, and when
	// nothing can be evicted its own item is evicted instead.
	EvictSkip     func(K, V) bool
	Capacity      int64                              // Defaults to 100.
	RLock         bool                               // Whether to use an RLock when possible. Defaults to false.
	MapCreator    func() maps.Map[K, *CacheValue[V]] // defaults to maps.Sync.
	PolicyCreator func() policy.Policy[K]            // defaults to policy.NewARC.

	// Idle shrinking: after each IdleInterval that was quiet (see IdleUsedFraction), the coldest
	// items are evicted so the Size above IdleMinSize decays with IdleHalfLife. Busy intervals
	// pause it. Capacity is never changed by it.

	// Quiet time for the Size above IdleMinSize to halve. Defaults to 0, no shrinking.
	IdleHalfLife time.Duration
	// How often to shrink, and the window use is measured over. Defaults to IdleHalfLife/10, at least 1ms.
	IdleInterval time.Duration
	// Floor for shrinking, in Capacity units. Defaults to 0, can shrink to empty.
	IdleMinSize int64
	// An IdleInterval is quiet when the distinct items used in it (Get promotions and new key Sets)
	// total less than this fraction of Size. The Size then settles near used/IdleUsedFraction.
	// Defaults to 0, quiet only when nothing was used.
	IdleUsedFraction float64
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
	items           maps.Map[K, *CacheValue[V]]
	policy          policy.Policy[K]
	shrink          *idle.Shrinker // nil without IdleHalfLife. Its state is guarded by policyMu.

	cap    atomic.Int64
	size   atomic.Int64
	length atomic.Int64

	setImmediateEvicts atomic.Int64
	setSelfEvicts      atomic.Int64
	idleShrinkEvicts   atomic.Int64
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

	shrinkOpts := idle.Options{HalfLife: o.IdleHalfLife, MinSize: o.IdleMinSize, UsedFraction: o.IdleUsedFraction}

	c := &Cache[K, V]{
		expiration:      expiration,
		expirationEpoch: time.Now(),
		evict:           o.Evict,
		evictSkip:       o.EvictSkip,
		items:           o.MapCreator(),
		policy:          o.PolicyCreator(),
		policyMu:        policyMu,
		shrink:          idle.New(shrinkOpts),
	}
	c.cap.Store(o.Capacity)

	if c.shrink != nil {
		interval := o.IdleInterval
		if interval <= 0 {
			interval = max(o.IdleHalfLife/10, time.Millisecond)
		}
		shrinkEvery(weak.Make(c), interval)
	}
	return c
}

// Calls shrinkIdle every interval until the Cache is garbage collected.
func shrinkEvery[K comparable, V any](wp weak.Pointer[Cache[K, V]], interval time.Duration) {
	// Only the weak pointer is captured, a strong one would keep the Cache from being collected.
	var tick func()
	tick = func() {
		c := wp.Value()
		if c == nil {
			return
		}
		c.shrinkIdle()
		time.AfterFunc(interval, tick)
	}
	time.AfterFunc(interval, tick)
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
	a.promote(k, nil)
}

// Promote that also marks k's value used for idle shrinking. v is k's value, or nil to look it up.
func (a *Cache[K, V]) promote(k K, v *CacheValue[V]) {
	if !a.policyMu.TryLock() {
		return // fast path for high contention, that do not promote.
	}
	defer a.policyMu.Unlock()

	if !a.policy.Promote(k) || a.shrink == nil {
		return
	}
	if v == nil {
		var ok bool
		if v, ok = a.items.Get(k); !ok {
			return
		}
	}
	a.shrink.Use(&v.touched, v.size)
}

// Promotes.
func (a *Cache[K, V]) Get(k K) (_ V, ok bool) {
	v, ok := a.get(k)
	if !ok {
		return a.zero, false
	}

	a.promote(k, v)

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
	a.panicPolicyAdd(k, av)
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

// Makes room for size before an evictSkip insert. noSpace when nothing else can be evicted.
func (a *Cache[K, V]) evictsFor(size uint32) (noSpace bool) {
	if !a.evictBool.Swap(true) { // old was false, no other evict loop running so run it here
		defer a.evictBool.Store(false)
		return a.evictsToCap()
	}

	// Another evict loop is running. Free at least size here rather than skipping the
	// insert, so inserts can't outpace eviction.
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
		a.size.Add(-int64(v.size))
		a.evict(k, v.v)
	}
	a.policy.Clear()
}

// One idle shrinking pass, ending the current IdleInterval. shrink must not be nil.
func (a *Cache[K, V]) shrinkIdle() {
	a.policyMu.Lock()
	toFree, floor := a.shrink.Pass(a.size.Load())
	a.policyMu.Unlock()

	// Counting freed rather than watching Size bounds the work if concurrent Sets keep adding.
	var freed, evicted int64
	var short bool
	for float64(freed) < toFree {
		if a.size.Load() <= floor {
			short = true
			break
		}
		n, noSpace := a.evictSingle()
		if noSpace {
			short = true
			break
		}
		freed += int64(n)
		evicted++
	}

	a.policyMu.Lock()
	a.shrink.Settle(toFree, freed, short)
	a.policyMu.Unlock()

	a.idleShrinkEvicts.Add(evicted)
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

	var usedFraction float64
	if a.shrink != nil {
		usedFraction = a.shrink.UsedFraction()
	}

	return map[string]any{
		"policy":             a.policy.Stats(),
		"setImmediateEvicts": a.setImmediateEvicts.Load(), // evictSkip SetS items evicted instead of inserted, since nothing else could be evicted
		"setSelfEvicts":      a.setSelfEvicts.Load(),      // evictions by SetS callers while another evict ran
		"idleShrinkEvicts":   a.idleShrinkEvicts.Load(),   // evictions by idle shrinking
		"idleUsedFraction":   usedFraction,                // used fraction of the last IdleInterval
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

func (a *Cache[K, V]) panicPolicyAdd(k K, v *CacheValue[V]) {
	a.policyMu.Lock()
	defer a.policyMu.Unlock()

	if !a.policy.Add(k) {
		panic(errutil.New(errutil.Tags{"alreadyInPolicy": k}))
	}
	if a.shrink != nil {
		a.shrink.Use(&v.touched, v.size)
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
