// Package idle decides how much of a cache's size to give back while the cache is quiet.
package idle

import (
	"math"
	"time"
)

type Options struct {
	HalfLife time.Duration // Quiet time for the size above MinSize to halve.
	MinSize  int64         // Floor to shrink to.
	// A window is quiet when the size used in it is less than this fraction of the size.
	// 0 means quiet only when nothing was used.
	UsedFraction float64
}

// Decides how much of a cache's size to give back while it is quiet. Use is measured in
// windows that each Pass ends. Not concurrent safe.
type Shrinker struct {
	o Options

	epoch        uint32 // current window
	used         int64  // distinct size used in the current window
	usedFraction float64
	lastPass     time.Time
	carry        float64 // size owed to the decay when positive, freed ahead of it when negative
}

// nil when o.HalfLife <= 0, meaning no shrinking.
func New(o Options) *Shrinker {
	if o.HalfLife <= 0 {
		return nil
	}
	o.MinSize = max(0, o.MinSize)
	o.UsedFraction = max(0, o.UsedFraction)

	// epoch starts at 1 so a zero touched marker is never in the current window.
	return &Shrinker{o: o, epoch: 1, lastPass: time.Now()}
}

// Counts size as used in the current window, at most once per item. touched is the item's
// own marker, zero before its first use.
func (s *Shrinker) Use(touched *uint32, size uint32) {
	if *touched == s.epoch {
		return
	}
	*touched = s.epoch
	s.used += int64(size)
}

// Ends the current window. When it was quiet, returns how much to free so the size above
// the floor decays with the half life over the time since the previous Pass, and the floor
// to stop freeing at. Follow each Pass with Settle.
func (s *Shrinker) Pass(size int64) (toFree float64, floor int64) {
	now := time.Now()
	elapsed := now.Sub(s.lastPass)
	s.lastPass = now

	used := s.used
	s.used = 0
	s.epoch++

	s.usedFraction = 0
	if size > 0 {
		s.usedFraction = float64(used) / float64(size)
	}

	floor = s.o.MinSize
	if size <= floor {
		s.carry = 0
		return 0, floor
	}
	quiet := used == 0 || float64(used) < s.o.UsedFraction*float64(size)
	if !quiet || elapsed <= 0 {
		return 0, floor // busy pauses the decay, keeping the carry.
	}

	keep := math.Exp2(-float64(elapsed) / float64(s.o.HalfLife))

	// Items are freed whole, so a pass frees over or under its share. The carry evens that
	// out so frequent passes follow the same curve as infrequent ones. It is taken here and
	// Settle adds back the difference, so passes that overlap still add up.
	toFree = float64(size-floor)*(1-keep) + s.carry
	s.carry = 0
	return toFree, floor
}

// Records what was freed for a Pass's toFree. short when freeing stopped before toFree, at
// the floor or with nothing left to free.
func (s *Shrinker) Settle(toFree float64, freed int64, short bool) {
	if short {
		return // drop what's owed rather than catching up later in a burst.
	}
	s.carry += toFree - float64(freed)
}

// Fraction of the size used in the window the last Pass ended.
func (s *Shrinker) UsedFraction() float64 {
	return s.usedFraction
}
