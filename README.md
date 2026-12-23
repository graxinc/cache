# cache

[![Go Reference](https://pkg.go.dev/badge/github.com/graxinc/cache.svg)](https://pkg.go.dev/github.com/graxinc/cache)

## Purpose

Memory caching with the following focus:
- High concurrent throughput
- Size bounding using individual item sizes
- High hit ratio with varying concurrent access patterns
- Reference tracking for shared resource cleanup

## Usage

### Cache

Simple usage is a `Get` and `Set`:
```
a := cache.NewCache(cache.CacheOptions[string, int]{Capacity: 100})

v, ok := a.Get("hello")
if !ok {
    v = makeExpensiveValue()
    a.Set("hello", v)
}

// use v
```

### Counting
`counting.Cache` tracks Release calls until all Get callers are done with their fetched value. Useful for reused buffers or data that needs cleanup:

```
type value struct {
  data []byte
}

func (v value) Release() {
  dataPool.Put(v.data)
}

a := counting.NewCache(counting.CacheOptions[string, int]{})

v, ok := a.Get("key1")
if !ok {
    // load data in reused buffer
    d := dataPool.Get()
    d = append(d[:0], ...key1 data...)

    v = a.Set("key1", value{data: d})
}
defer v.Release()

// use v.Value().data
```

Usages that require another structure outside the cache (perhaps ordered lists) could use `Promote` and `CacheOptions.Evict`.

`SetS` is available when individual value sizes are known.

`SetLargerCapacity` is available for cases when the cache is representing a value outside memory (such as the filesystem).

### Idle shrinking

A cache that is not being used can give back space, down to a floor, without changing its `Capacity`:

```
a := cache.NewCache(cache.CacheOptions[string, []byte]{
    Capacity:         1 << 30,
    IdleHalfLife:     30 * time.Minute, // quiet time for the Size above IdleMinSize to halve
    IdleInterval:     5 * time.Minute,  // defaults to IdleHalfLife/10
    IdleMinSize:      100 << 20,        // never shrink below this
    IdleUsedFraction: 0.05,             // an interval is quiet when under 5% of Size was used in it
})
```

Every `IdleInterval` the cache measures the distinct items used in that interval (Get promotions and new key Sets). When that is under `IdleUsedFraction` of `Size`, the coldest items are evicted so the excess above `IdleMinSize` decays with `IdleHalfLife`. Busy intervals pause the decay, and Sets grow the cache back up to `Capacity`.

With a small hot set the cache settles near `max(IdleMinSize, hot / IdleUsedFraction)`, keeping the hot set plus the warmest of the rest. With the default `IdleUsedFraction` of 0 it only shrinks when nothing at all was used.

Some guidance:
- `IdleInterval` should be at least the reuse period of data you consider hot, since only use within an interval counts.
- `IdleHalfLife` of 10x `IdleInterval` or more, as the default gives, keeps each interval's eviction small.
- `IdleUsedFraction` above about 0.25 keeps little headroom over the hot set, so shifts in it cause misses.

The interval timer holds only a weak reference, so the cache is still garbage collected normally.

## Design

### Cache

For both `Get` and `Set` calls, the map / policy split combined with the atomic guarantee on map add allows separation of their operations for less blocking and lower contention.
For `Get` we skip the policy promotion on contention, however on `Set` the policy add is never skipped to avoid trashing the ARC policy's tuning.

### Counting

`counting.Cache` uses atomic counters and booleans with optimistic compare-and-swap loops to track `Release`s of returned `Handle`s.

## Improvements

- Remaining contention within policy add.
  - Any minor optimizations within the ARC policy would reduce time and thus improve contention.
  - Ability to peek a slice of evictions in the policy could allow the cache to use a single lock for the eviction loop.
- Tests and benchmarks are light in a few places.
- counting.Node.Handle() is a significant source of garbage.
