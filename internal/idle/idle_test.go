package idle_test

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/graxinc/cache/internal/idle"
)

func TestNew_disabled(t *testing.T) {
	t.Parallel()

	if s := idle.New(idle.Options{}); s != nil {
		t.Fatal(s)
	}
	if s := idle.New(idle.Options{HalfLife: -time.Second}); s != nil {
		t.Fatal(s)
	}
}

func TestShrinker_Use(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: time.Minute})
		pass := func(size int64, wantFraction float64) {
			t.Helper()
			toFree, _ := s.Pass(size) // no time passes, so only measures
			if toFree != 0 {
				t.Fatal(toFree)
			}
			s.Settle(toFree, 0, false)
			if f := s.UsedFraction(); f != wantFraction {
				t.Fatal(f)
			}
		}

		var a, b uint32
		s.Use(&a, 3)
		s.Use(&a, 3) // same window, counted once
		s.Use(&b, 7)
		pass(100, 0.1)

		s.Use(&a, 3) // counted again in the next window
		pass(100, 0.03)

		pass(100, 0)
		pass(0, 0)
	})
}

func TestShrinker_Pass_quiet(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		fraction float64
		used     uint32
		wantFree bool
	}{
		{"nothing used", 0, 0, true},
		{"any use with zero fraction", 0, 1, false},
		{"under fraction", 0.05, 4, true},
		{"at fraction", 0.05, 5, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				s := idle.New(idle.Options{HalfLife: time.Minute, UsedFraction: c.fraction})
				if c.used > 0 {
					var m uint32
					s.Use(&m, c.used)
				}
				time.Sleep(time.Minute)
				toFree, _ := s.Pass(100)
				if got := toFree > 0; got != c.wantFree {
					t.Fatal(toFree)
				}
			})
		})
	}
}

func TestShrinker_Pass_decay(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: 10 * time.Minute, MinSize: 200})

		time.Sleep(10 * time.Minute) // one half life
		toFree, floor := s.Pass(1000)
		if toFree != 400 || floor != 200 {
			t.Fatal(toFree, floor)
		}
		s.Settle(toFree, 400, false)

		time.Sleep(24 * time.Hour) // all of the excess
		toFree, _ = s.Pass(600)
		if toFree != 400 {
			t.Fatal(toFree)
		}
		s.Settle(toFree, 400, false)

		time.Sleep(24 * time.Hour) // at floor
		toFree, _ = s.Pass(200)
		if toFree != 0 {
			t.Fatal(toFree)
		}
		s.Settle(toFree, 0, false)
	})
}

func TestShrinker_carry_frequentPasses(t *testing.T) {
	t.Parallel()

	for _, itemSize := range []int64{1, 7} {
		t.Run(fmt.Sprint(itemSize), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				o := idle.Options{HalfLife: 10 * time.Minute}
				once, often := idle.New(o), idle.New(o)
				onceSize, oftenSize := int64(7000), int64(7000)

				for range 600 { // a half life of 1s passes
					time.Sleep(time.Second)
					shrink(often, &oftenSize, itemSize)
				}
				shrink(once, &onceSize, itemSize)

				if onceSize != 3500 {
					t.Fatal(onceSize)
				}
				if d := oftenSize - onceSize; d < -itemSize || d > itemSize {
					t.Fatal(oftenSize)
				}
			})
		})
	}
}

func TestShrinker_carry_busyKeeps(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: time.Minute})

		time.Sleep(time.Minute)
		toFree, _ := s.Pass(100)
		s.Settle(toFree, 53, false) // 3 ahead

		var m uint32
		s.Use(&m, 1)
		time.Sleep(time.Minute)
		toFree, _ = s.Pass(47) // busy
		if toFree != 0 {
			t.Fatal(toFree)
		}
		s.Settle(toFree, 0, false)

		time.Sleep(time.Minute)
		toFree, _ = s.Pass(47)
		if toFree != 47.0/2-3 {
			t.Fatal(toFree)
		}
	})
}

func TestShrinker_carry_shortDrops(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: time.Minute})

		time.Sleep(time.Minute)
		toFree, _ := s.Pass(100)
		s.Settle(toFree, 10, true) // nothing else to free, the other 40 is dropped

		time.Sleep(time.Minute)
		toFree, _ = s.Pass(90)
		if toFree != 45 {
			t.Fatal(toFree)
		}
	})
}

func TestShrinker_carry_floorDrops(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: time.Minute, MinSize: 10})

		time.Sleep(time.Minute)
		toFree, _ := s.Pass(110)
		s.Settle(toFree, 53, false) // 3 ahead

		time.Sleep(time.Minute)
		toFree, _ = s.Pass(10)
		if toFree != 0 {
			t.Fatal(toFree)
		}
		s.Settle(toFree, 0, false)

		time.Sleep(time.Minute)
		toFree, _ = s.Pass(110)
		if toFree != 50 {
			t.Fatal(toFree)
		}
	})
}

func TestShrinker_carry_overlappingPasses(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		s := idle.New(idle.Options{HalfLife: time.Minute})

		time.Sleep(time.Minute)
		toFree, _ := s.Pass(100)
		s.Settle(toFree, 52, false) // 2 ahead

		// two passes before either settles, as concurrent callers do.
		time.Sleep(time.Minute)
		first, _ := s.Pass(48)
		time.Sleep(time.Minute)
		second, _ := s.Pass(48)
		if first != 22 || second != 24 { // the first takes the carry
			t.Fatal(first, second)
		}
		s.Settle(second, 25, false) // 1 ahead
		s.Settle(first, 23, false)  // 1 ahead

		time.Sleep(time.Minute)
		toFree, _ = s.Pass(100)
		if toFree != 48 {
			t.Fatal(toFree)
		}
	})
}

// Frees whole items of itemSize until toFree, as a cache does.
func shrink(s *idle.Shrinker, size *int64, itemSize int64) {
	toFree, floor := s.Pass(*size)

	var freed int64
	var short bool
	for float64(freed) < toFree {
		if *size <= floor {
			short = true
			break
		}
		*size -= itemSize
		freed += itemSize
	}
	s.Settle(toFree, freed, short)
}
