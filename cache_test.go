package cache_test

import (
	"fmt"
	"maps"
	"math/rand"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/graxinc/cache"
	cmaps "github.com/graxinc/cache/maps"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/pkg/profile"
)

func TestCache_getSet(t *testing.T) {
	t.Parallel()

	var evicts string
	evict := func(k string, v any) {
		evicts += fmt.Sprint(k) + "=" + fmt.Sprint(v) + ","
	}
	a := cache.NewCache(cache.CacheOptions[string, any]{Capacity: 2, Evict: evict})

	checkAll(t, a, nil)
	checkSize(t, a, 0, 0)

	a.Set("a", "aa")
	a.Set("a", "another")

	checkAll(t, a, map[string]any{
		"a": "another",
	})
	checkSize(t, a, 1, 1)

	a.Set("1", 11)
	a.Set("2", 22)
	a.Set("3", 33)

	checkAll(t, a, map[string]any{
		"2": 22,
		"3": 33,
	})
	checkSize(t, a, 2, 2)

	if evicts != "a=aa,a=another,1=11," {
		t.Fatal(evicts)
	}
}

func TestCache_promote(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, any]{Capacity: 3})

	for _, k := range []string{"a", "b", "c"} {
		a.Set(k, k+k)
	}

	for _, k := range []string{"a", "b", "c"} {
		if v, ok := a.Peek(k); !ok || v != k+k {
			t.Fatal(k, ok, v)
		}
	}

	a.Promote("b")
	a.Set("d", "dd")
	a.Promote("b")
	a.Set("e", "ee")

	for _, k := range []string{"b", "d", "e"} {
		if v, ok := a.Peek(k); !ok || v != k+k {
			t.Fatal(k, ok, v)
		}
	}
	for _, k := range []string{"a", "c"} {
		if _, ok := a.Peek(k); ok {
			t.Fatal(k)
		}
	}
}

func TestCache_peek(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, any]{Capacity: 3})

	for _, k := range []string{"a", "b", "c"} {
		a.Set(k, k+k)
	}

	for _, k := range []string{"a", "b", "c"} {
		if v, ok := a.Peek(k); !ok || v != k+k {
			t.Fatal(k, ok, v)
		}
	}

	a.Peek("b") // should not promote
	a.Set("d", "dd")
	a.Peek("b") // should not promote
	a.Set("e", "ee")

	for _, k := range []string{"c", "d", "e"} {
		if v, ok := a.Peek(k); !ok || v != k+k {
			t.Fatal(k, ok, v)
		}
	}
	for _, k := range []string{"a", "b"} {
		if _, ok := a.Peek(k); ok {
			t.Fatal(k)
		}
	}
}

func TestCache_evict(t *testing.T) {
	t.Parallel()

	var evicts string
	evict := func(k string, v any) {
		evicts += fmt.Sprint(k) + "=" + fmt.Sprint(v) + ","
	}
	a := cache.NewCache(cache.CacheOptions[string, any]{Capacity: 10, Evict: evict})

	a.Set("a", "aa")
	a.Set("b", "bb")
	a.Set("c", "cc")
	a.Get("a")

	noSpace := a.Evict()
	diffFatal(t, false, noSpace)
	diffFatal(t, "b=bb,", evicts)
	evicts = ""

	noSpace = a.Evict()
	diffFatal(t, false, noSpace)
	diffFatal(t, "c=cc,", evicts)
	evicts = ""

	noSpace = a.Evict()
	diffFatal(t, false, noSpace)
	diffFatal(t, "a=aa,", evicts)
	evicts = ""

	noSpace = a.Evict()
	diffFatal(t, true, noSpace)
	diffFatal(t, "", evicts)

	size := a.Capacity()
	diffFatal(t, int64(10), size)
}

func TestCache_random(t *testing.T) {
	t.Parallel()

	var evicts atomic.Int64
	evict := func(k, v int) {
		if v != k*2 {
			t.Error(k, v)
		}
		evicts.Add(1)
	}

	type kv struct {
		k, v int
	}

	var kvs []kv
	for i := range 10_000 {
		kvs = append(kvs, kv{i, i * 2})
	}

	o := cache.CacheOptions[int, int]{Capacity: int64(len(kvs) / 10), Evict: evict}
	a := cache.NewCache(o)

	do := func(seed int64) {
		rando := rand.New(rand.NewSource(seed)) //nolint:gosec
		for range len(kvs) * 10 {
			idx := rando.Intn(len(kvs))
			kv := kvs[idx]

			got, ok := a.Get(kv.k)
			if !ok {
				a.Set(kv.k, kv.v)
				continue
			}
			if got != kv.v {
				t.Fatal(kv, got)
			}
		}
	}

	rando := rand.New(rand.NewSource(1)) //nolint:gosec

	var wg sync.WaitGroup
	for range 10 {
		seed := rando.Int63()
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(seed)
		}()
	}
	wg.Wait()

	if evicts.Load() == 0 {
		t.Fatal("expected evicts")
	}
	t.Log("evicts", evicts.Load())
}

func TestCache_Sizer_race(t *testing.T) {
	t.Parallel()

	type cacheVal struct {
		size uint32
	}

	o := cache.CacheOptions[int, cacheVal]{Capacity: 1000}
	a := cache.NewCache(o)

	const goroutines = 10
	goLoop := func(id int) {
		for range 100 {
			val := cacheVal{uint32(1 + id%goroutines)}
			a.SetS(1, val, val.size)
		}
	}

	loopsAndCheck := func() {
		var wg sync.WaitGroup
		for i := range goroutines {
			wg.Add(1)
			go func() {
				defer wg.Done()
				goLoop(i)
			}()
		}
		wg.Wait()

		var size int64
		for _, v := range a.All() {
			size += int64(v.size)
		}
		if a.Size() != size {
			t.Fatal("expected equal, walked size", size, "cache size", a.Size())
		}
	}

	for range 1000 {
		loopsAndCheck()
	}
}

func TestCache_ExistingEvict(t *testing.T) {
	t.Parallel()

	var evicts int
	evict := func(k string, v any) {
		evicts++
	}
	a := cache.NewCache(cache.CacheOptions[string, any]{Capacity: 99, Evict: evict})

	checkAll(t, a, nil)
	checkSize(t, a, 0, 0)

	a.Set("a", "1")
	a.Set("a", "2")
	a.Set("a", "3")

	checkAll(t, a, map[string]any{
		"a": "3",
	})
	checkSize(t, a, 1, 1)

	if evicts != 2 {
		t.Fatal(evicts)
	}
}

func TestCache_Clear_evicts(t *testing.T) {
	t.Parallel()

	var evicts []int
	evict := func(k int, _ string) {
		evicts = append(evicts, k)
	}
	a := cache.NewCache(cache.CacheOptions[int, string]{Capacity: 2, Evict: evict})

	a.Set(1, "a")
	a.Set(2, "b")

	a.Clear()

	diffFatal(t, []int{1, 2}, evicts, sprintSorter[int]())
}

func TestCache_Clear_random(t *testing.T) {
	t.Parallel()

	o := cache.CacheOptions[int, struct{}]{Capacity: 80}
	a := cache.NewCache(o)

	do := func(seed int) {
		rando := rand.New(rand.NewSource(int64(seed))) //nolint:gosec
		for range 100 {
			k := rando.Intn(100)
			a.Set(k, struct{}{})
		}

		a.Clear()

		for range 100 {
			k := rando.Intn(100)
			a.Set(k, struct{}{})
		}

		a.Clear()
	}

	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(i)
		}()
	}
	wg.Wait()

	if a.Size() != 0 {
		t.Fatal(a.Size())
	}

	for i := range 100 {
		if _, ok := a.Get(i); ok {
			t.Fatal("should not have val")
		}
	}
	checkAll(t, a, nil)
}

func TestCache_growPastCapacity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		available  int64
		wantLength int
		wantSize   int
	}{
		{0, 1, 1},
		{1, 39, 50},
		{3, 39, 50},
		{-1, 1, 1},
		{-3, 1, 1},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("avail=%v", c.available), func(t *testing.T) {
			// ensure we don't grow past capacity in an iterative way.

			rando := rand.New(rand.NewSource(5)) //nolint:gosec
			a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 4})

			for i := range 2000 {
				r := uint32(rando.Intn(3))
				a.SetAvailableCapacity(c.available, 50)
				a.SetS(i, struct{}{}, r)
			}

			checkSize(t, a, c.wantLength, int64(c.wantSize))
		})
	}

	t.Run("randomizedAvail", func(t *testing.T) {
		cases := []struct {
			iterations                int
			wantMin, wantMed, wantMax int64
		}{
			{10, 1, 5, 10},
			{100, 1, 3, 10},
			{2000, 1, 3, 23},
		}
		for _, c := range cases {
			t.Run(fmt.Sprintf("iterations=%v", c.iterations), func(t *testing.T) {
				rando := rand.New(rand.NewSource(5)) //nolint:gosec
				a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 4})
				// fill first
				for i := range 5 {
					a.SetS(-i, struct{}{}, 1)
				}
				if a.Size() != 4 { // precondition
					t.Fatal(a.Size())
				}

				var sizes []int64
				for i := range c.iterations {
					r := uint32(rando.Intn(3))
					avail := rando.Int63n(11) - 5 // [-5,5]
					a.SetAvailableCapacity(avail, 50)
					a.SetS(i, struct{}{}, r)

					sizes = append(sizes, a.Size())
				}

				slices.Sort(sizes)
				min := sizes[0]
				med := sizes[len(sizes)/2]
				max := sizes[len(sizes)-1]

				if min != c.wantMin {
					t.Fatal(min)
				}
				if med != c.wantMed {
					t.Fatal(med)
				}
				if max != c.wantMax {
					t.Fatal(max)
				}
			})
		}
	})
}

func TestCache_evictSkip_concurrentSetAtCapacity(t *testing.T) {
	t.Parallel()

	never := func(int, struct{}) bool { return false }
	a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 512, EvictSkip: never})
	for i := range 1024 {
		a.Set(-i-1, struct{}{})
	}

	// each round's keys are fewer than capacity and newest, so all must stay.
	const n = 128
	for round := range 50 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				<-start
				a.Set(round*n+i, struct{}{})
			})
		}
		close(start)
		wg.Wait()

		var missing []int
		for i := range n {
			if _, ok := a.Peek(round*n + i); !ok {
				missing = append(missing, i)
			}
		}
		if len(missing) > 0 {
			t.Fatal("round", round, "missing", len(missing), missing)
		}
	}

	if d := a.Stats()["setImmediateEvicts"]; d != int64(0) {
		t.Fatal(d)
	}
}

func TestCache_evictSkip_setImmediateEvicts(t *testing.T) {
	t.Parallel()

	always := func(int, struct{}) bool { return true }
	a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 1, EvictSkip: always})

	a.Set(1, struct{}{})
	a.Set(2, struct{}{}) // 1 can't be evicted, so 2 is evicted immediately.

	if _, ok := a.Peek(2); ok {
		t.Fatal("2 should be evicted")
	}
	if d := a.Stats()["setImmediateEvicts"]; d != int64(1) {
		t.Fatal(d)
	}
}

func TestCache_SetCapacity_nonPositive(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, struct{}]{Capacity: 2})

	if a.Capacity() != 2 { // precondition
		t.Fatal(a.Capacity())
	}

	a.SetCapacity(0)

	if a.Capacity() != 1 {
		t.Fatal(a.Capacity())
	}
}

func TestCache_SwapCapacity(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, struct{}]{Capacity: 2})

	if a.Capacity() != 2 { // precondition
		t.Fatal(a.Capacity())
	}

	if a.SwapCapacity(1, 3) {
		t.Fatal("expected false")
	}
	if a.Capacity() != 2 {
		t.Fatal(a.Capacity())
	}

	if !a.SwapCapacity(2, 3) {
		t.Fatal("expected true")
	}
	if a.Capacity() != 3 {
		t.Fatal(a.Capacity())
	}
}

func TestCache_Expiration(t *testing.T) {
	t.Parallel()

	do := func(t *testing.T, expiration time.Duration) {
		t.Parallel()

		a := cache.NewCache(cache.CacheOptions[int, any]{Capacity: 10, Expiration: expiration})

		setGet := func() {
			for timeout := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
				if time.Now().After(timeout) {
					t.Fatal("timeout")
				}

				a.Set(5, nil)
				checkKeys(t, a, 5)

				if _, ok := a.Get(5); ok { // precondition
					break
				}
			}
		}

		setGet()

		time.Sleep(max(time.Second, expiration))

		if _, ok := a.Get(5); ok {
			t.Fatal("expected not ok")
		}
		checkKeys(t, a)

		// refreshes the expiration
		setGet()
	}

	for _, exp := range []time.Duration{100 * time.Millisecond, time.Second, 2 * time.Second} {
		t.Run(fmt.Sprint(exp), func(t *testing.T) { do(t, exp) })
	}
}

func TestCache_Sizer(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, struct{}]{Capacity: 10})

	a.SetS("a", struct{}{}, 4)

	checkSize(t, a, 1, 4)

	a.SetS("b", struct{}{}, 6)

	checkKeys(t, a, "a", "b")
	checkSize(t, a, 2, 10)

	a.SetS("c", struct{}{}, 1)
	a.SetS("c", struct{}{}, 1)

	checkKeys(t, a, "b", "c")
	checkSize(t, a, 2, 7)
}

func TestCache_Sizer_random(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[string, struct{}]{Capacity: 1000})

	rando := rand.New(rand.NewSource(5)) //nolint:gosec

	var keys []string
	for i := range 1000 {
		keys = append(keys, strconv.Itoa(i))
	}

	for range 10_000 {
		n1 := rando.Intn(len(keys))
		n2 := rando.Intn(len(keys))
		n3 := uint32(rando.Intn(11))
		a.Get(keys[n1]) // to jiggle order.
		a.SetS(keys[n2], struct{}{}, n3)
	}

	if g := a.Size(); g != 1005 {
		t.Fatal(g)
	}
}

func TestCache_Stats(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[int, struct{}]{})

	a.Set(1, struct{}{})
	a.Set(2, struct{}{})
	a.Evict()
	a.Set(3, struct{}{})
	a.Promote(3)

	got := a.Stats()
	want := map[string]any{
		"policy": map[string]any{
			"b1Len":            int(1),
			"b2Len":            int(0),
			"t1Len":            int(1),
			"t1TargetFraction": float64(0),
			"t2Len":            int(1),
		},
		"setImmediateEvicts": int64(0),
		"setSelfEvicts":      int64(0),
		"idleShrinkEvicts":   int64(0),
		"idleUsedFraction":   float64(0),
	}
	diffFatal(t, want, got)
}

func TestCache_idle_stats(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{
			Capacity:     100,
			IdleHalfLife: time.Minute,
			IdleInterval: time.Minute,
			IdleMinSize:  50,
		})
		check := func(evicts int64, usedFraction float64) {
			t.Helper()
			stats := a.Stats()
			got := map[string]any{"evicts": stats["idleShrinkEvicts"], "usedFraction": stats["idleUsedFraction"]}
			diffFatal(t, map[string]any{"evicts": evicts, "usedFraction": usedFraction}, got)
		}

		for i := range 100 {
			a.Set(i, struct{}{})
		}
		time.Sleep(30 * time.Second) // use lands between passes
		check(0, 0)                  // no pass yet

		time.Sleep(time.Minute)
		check(0, 1) // the fill

		time.Sleep(time.Minute)
		check(25, 0) // quiet half-life above IdleMinSize

		a.Get(99)
		a.Get(98)
		a.Get(97)
		time.Sleep(time.Minute)
		check(25, 0.04) // 3 of 75
	})
}

func TestCache_idle_decay(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{
			Capacity:     1000,
			IdleHalfLife: 10 * time.Minute,
			IdleInterval: 10 * time.Minute,
			IdleMinSize:  200,
		})
		for i := range 1000 {
			a.Set(i, struct{}{})
		}

		time.Sleep(10*time.Minute + time.Second) // the fill was use
		checkSize(t, a, 1000, 1000)

		time.Sleep(10 * time.Minute) // one quiet half-life
		checkSize(t, a, 600, 600)

		if c := a.Capacity(); c != 1000 {
			t.Fatal(c)
		}
		for i := range 1000 { // regrows
			a.Set(1000+i, struct{}{})
		}
		checkSize(t, a, 1000, 1000)
	})
}

func TestCache_idle_hotSet(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{
			Capacity:         1000,
			IdleHalfLife:     30 * time.Minute,
			IdleInterval:     time.Minute,
			IdleUsedFraction: 0.05,
		})
		for i := range 1000 {
			a.Set(i, struct{}{})
		}
		time.Sleep(30 * time.Second) // use lands between passes
		interval := func() {
			for k := range 10 {
				a.Get(k)
			}
			time.Sleep(time.Minute)
		}

		for range 200 {
			interval()
		}
		settled := a.Size()
		if settled < 190 || settled > 200 { // hot / IdleUsedFraction = 10 / 0.05
			t.Fatal(settled)
		}

		for range 100 {
			interval()
		}
		if s := a.Size(); s != settled {
			t.Fatal(settled, s)
		}
		for k := range 10 {
			if _, ok := a.Peek(k); !ok {
				t.Fatal("hot key evicted", k)
			}
		}
	})
}

func TestCache_idle_use(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{
			Capacity:         100,
			IdleHalfLife:     time.Hour,
			IdleInterval:     time.Minute,
			IdleUsedFraction: 0.02, // with about 100 items, 2 distinct uses are busy and 1 is quiet
		})
		for i := range 100 {
			a.Set(i, struct{}{})
		}
		time.Sleep(30 * time.Second) // use lands between passes
		shrank := func() bool {      // by the pass that ends the interval
			before := a.Size()
			time.Sleep(time.Minute)
			return a.Size() < before
		}

		if shrank() {
			t.Fatal("new keys are use")
		}

		for range 50 {
			a.Get(99)
		}
		if !shrank() {
			t.Fatal("repeats are one use")
		}

		a.Get(98)
		a.Promote(97)
		if shrank() {
			t.Fatal("Get and Promote are use")
		}

		a.Get(96)             // the one use
		a.Set(95, struct{}{}) // replace
		a.Peek(94)
		a.Get(1000) // miss
		a.Evict()
		if !shrank() {
			t.Fatal("a replace, Peek, miss or Evict was use")
		}
	})
}

func TestCache_idle_defaultInterval(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 1000, IdleHalfLife: 10 * time.Minute})
		for i := range 1000 {
			a.Set(i, struct{}{})
		}

		// The fill makes the first pass busy, so the second, at 2*IdleHalfLife/10, shrinks first.
		time.Sleep(2*time.Minute - time.Second)
		checkSize(t, a, 1000, 1000)
		time.Sleep(2 * time.Second)
		if s := a.Size(); s >= 1000 {
			t.Fatal(s)
		}

		time.Sleep(time.Hour)
		if s := a.Size(); s > 100 {
			t.Fatal(s)
		}
	})
}

func TestCache_idle_disabled(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{Capacity: 10, IdleInterval: time.Minute})
		for i := range 10 {
			a.Set(i, struct{}{})
		}
		time.Sleep(24 * time.Hour)
		checkSize(t, a, 10, 10)
	})
}

func TestCache_idle_evictSkip(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		skip := func(k int, _ struct{}) bool { return k%2 == 0 }
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{
			Capacity:     10,
			EvictSkip:    skip,
			IdleHalfLife: time.Minute,
			IdleInterval: time.Minute,
		})
		for i := range 10 {
			a.Set(i, struct{}{})
		}

		time.Sleep(24 * time.Hour) // passes keep returning once nothing can be evicted
		checkKeys(t, a, 0, 2, 4, 6, 8)
	})
}

func TestCache_idle_concurrent(t *testing.T) {
	t.Parallel()

	a := cache.NewCache(cache.CacheOptions[int, struct{}]{
		Capacity:         100,
		IdleHalfLife:     time.Millisecond,
		IdleInterval:     time.Millisecond,
		IdleUsedFraction: 0.5,
	})

	var users sync.WaitGroup
	for seed := range 8 {
		users.Go(func() {
			rando := rand.New(rand.NewSource(int64(seed))) //nolint:gosec
			for range 10_000 {
				k := rando.Intn(200)
				switch rando.Intn(4) {
				case 0:
					a.Set(k, struct{}{})
				case 1:
					a.Evict()
				default:
					a.Get(k)
				}
			}
		})
	}
	users.Wait()

	// quiet now, so passes drain it, which needs Len and Size to have stayed consistent.
	for timeout := time.Now().Add(10 * time.Second); a.Len() > 0; time.Sleep(time.Millisecond) {
		if time.Now().After(timeout) {
			t.Fatal("not drained", a.Len(), a.Size())
		}
	}
	checkSize(t, a, 0, 0)
	checkAll(t, a, nil)
}

func TestCache_idle_collectable(t *testing.T) {
	t.Parallel()

	cleaned := make(chan struct{})
	func() {
		a := cache.NewCache(cache.CacheOptions[int, struct{}]{IdleHalfLife: time.Hour})
		a.Set(1, struct{}{})
		runtime.AddCleanup(a, func(c chan struct{}) { close(c) }, cleaned)
	}()

	for range 100 {
		runtime.GC()
		select {
		case <-cleaned:
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("not collected, the shrink timer holds the cache")
}

func BenchmarkCache_memory(b *testing.B) {
	rando := rand.New(rand.NewSource(5)) //nolint:gosec

	var keys []string
	buf := make([]byte, 20) // hash-like length
	for range 1_000_000 {
		randRead(b, rando, buf)

		keys = append(keys, string(buf))
	}

	b.ReportAllocs()

	a := cache.NewCache(cache.CacheOptions[string, struct{}]{Capacity: 100_000})

	getSet := func() {
		n1 := rando.Intn(len(keys))
		n2 := rando.Intn(len(keys))
		a.Get(keys[n1]) // to jiggle order.
		a.Set(keys[n2], struct{}{})
	}

	for range 2_000_000 { // fill
		getSet()
	}

	defer profile.Start(profile.MemProfile).Stop()

	for range b.N {
		getSet()
	}
}

func BenchmarkCache_getSet(b *testing.B) {
	rando := rand.New(rand.NewSource(5)) //nolint:gosec

	type key struct {
		a int
		b *string
		c *string
	}
	type kv struct {
		key
		v string
	}

	const (
		items         = 10_000
		capacity      = items / 10
		setSize       = 100
		setIterations = 1000 // roughly the hit ratio
	)

	var kvs []kv
	buf := make([]byte, 20) // hash-like length
	for i := range items {
		randRead(b, rando, buf)

		s := string(buf)
		b := s + "b"
		c := s + "c"

		key := key{i, &b, &c}
		v := s + "val"
		kvs = append(kvs, kv{key, v})
	}

	o := cache.CacheOptions[key, string]{Capacity: int64(capacity)}
	a := cache.NewCache(o)

	var hit, miss atomic.Uint64

	getSet := func(seed int64) {
		rando := rand.New(rand.NewSource(seed)) //nolint:gosec

		var kvSet []kv // to have a desired hit ratio
		for range setSize {
			idx := rando.Intn(len(kvs))
			kvSet = append(kvSet, kvs[idx])
		}

		for range setIterations {
			for _, kv := range kvSet {
				if _, ok := a.Get(kv.key); ok {
					hit.Add(1)
					continue
				}
				miss.Add(1)
				a.Set(kv.key, kv.v)
			}
		}
	}

	benchDo := func() {
		var wg sync.WaitGroup
		for range 20 {
			seed := rando.Int63()
			wg.Add(1)
			go func() {
				defer wg.Done()
				getSet(seed)
			}()
		}
		wg.Wait()
	}

	defer profile.Start(profile.ClockProfile).Stop()

	for range b.N {
		benchDo()
	}

	h, m := hit.Load(), miss.Load()
	b.Log("hit/miss/ratio", h, m, float64(h)/float64(m))
}

func BenchmarkCache_getSet_bucketed(b *testing.B) {
	rando := rand.New(rand.NewSource(5)) //nolint:gosec

	type kv struct {
		k, v int
	}

	const (
		items         = 10_000
		capacity      = items / 10
		setSize       = 100
		setIterations = 1000 // roughly the hit ratio
	)

	var kvs []kv
	for i := range items {
		kvs = append(kvs, kv{i, i * 2})
	}

	o := cache.CacheOptions[int, int]{
		Capacity: int64(capacity),
		MapCreator: func() cmaps.Map[int, *cache.CacheValue[int]] {
			return cmaps.NewBucketed[int, *cache.CacheValue[int]](0)
		},
	}
	a := cache.NewCache(o)

	var hit, miss atomic.Uint64

	getSet := func(seed int64) {
		rando := rand.New(rand.NewSource(seed)) //nolint:gosec

		var kvSet []kv // to have a desired hit ratio
		for range setSize {
			idx := rando.Intn(len(kvs))
			kvSet = append(kvSet, kvs[idx])
		}

		for range setIterations {
			for _, kv := range kvSet {
				if _, ok := a.Get(kv.k); ok {
					hit.Add(1)
					continue
				}
				miss.Add(1)
				a.Set(kv.k, kv.v)
			}
		}
	}

	benchDo := func() {
		var wg sync.WaitGroup
		for range 20 {
			seed := rando.Int63()
			wg.Add(1)
			go func() {
				defer wg.Done()
				getSet(seed)
			}()
		}
		wg.Wait()
	}

	defer profile.Start(profile.ClockProfile).Stop()

	for range b.N {
		benchDo()
	}

	h, m := hit.Load(), miss.Load()
	b.Log("hit/miss/ratio", h, m, float64(h)/float64(m))
}

func checkAll[K comparable, V any](t testing.TB, c *cache.Cache[K, V], want map[K]V) {
	t.Helper()

	got := maps.Collect(c.All())
	diffFatal(t, want, got, cmpopts.EquateEmpty())
}

func checkKeys[K comparable, V any](t testing.TB, c *cache.Cache[K, V], want ...K) {
	t.Helper()

	all := maps.Collect(c.All())
	got := slices.Collect(maps.Keys(all))
	diffFatal(t, want, got, sprintSorter[K](), cmpopts.EquateEmpty())
}

func checkSize[K comparable, V any](t testing.TB, c *cache.Cache[K, V], length int, size int64) {
	t.Helper()
	if v := c.Len(); v != length {
		t.Fatal(v)
	}
	if v := c.Size(); v != size {
		t.Fatal(v)
	}
}

func diffFatal(t testing.TB, want, got any, opts ...cmp.Option) {
	t.Helper()
	if d := cmp.Diff(want, got, opts...); d != "" {
		t.Fatalf("(-want +got):\n%v", d)
	}
}

func randRead(t testing.TB, r *rand.Rand, p []byte) {
	t.Helper()
	if _, err := r.Read(p); err != nil {
		t.Fatal(err)
	}
}

func sprintSorter[T any]() cmp.Option {
	return cmpopts.SortSlices(func(a, b T) bool {
		return fmt.Sprint(a) < fmt.Sprint(b)
	})
}
