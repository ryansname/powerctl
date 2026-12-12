package main

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// loadProfileDays is how much history the base-load profile keeps. Long enough
// for four of each weekday, short enough to follow the season.
const loadProfileDays = 28

// loadProfileSlot is the profile's resolution, matching the planner's slots.
const loadProfileSlot = 10 * time.Minute

// LoadProfile is the house's base load (load excluding the miner and the car)
// per 10-min slot of the day over the last loadProfileDays, from which the
// planner forecasts by percentile. It is built from live readings and persisted
// so a restart doesn't throw the history away.
type LoadProfile struct {
	// Days maps a local date (2006-01-02) to its 144 slot means in W; NaN-free,
	// with -1 for a slot that had no readings.
	Days map[string][]float64 `json:"days"`

	slotStart time.Time
	sum, secs float64
	last      time.Time
}

func newLoadProfile() *LoadProfile {
	return &LoadProfile{Days: map[string][]float64{}}
}

func slotsPerDay() int { return int(24 * time.Hour / loadProfileSlot) }

func slotOfDay(t time.Time) int {
	t = t.Local()
	return (t.Hour()*60 + t.Minute()) / int(loadProfileSlot/time.Minute)
}

// Add folds a reading at t into the current slot, weighted by the time since
// the previous reading. It reports whether a slot was completed (so the caller
// can persist).
func (lp *LoadProfile) Add(t time.Time, baseW float64) bool {
	start := t.Truncate(loadProfileSlot)
	completed := false
	if !lp.slotStart.IsZero() && !start.Equal(lp.slotStart) {
		completed = lp.closeSlot()
	}
	if !start.Equal(lp.slotStart) {
		lp.slotStart, lp.sum, lp.secs = start, 0, 0
		lp.last = t
	}
	dt := t.Sub(lp.last).Seconds()
	if dt > 0 && dt < 60 {
		lp.sum += baseW * dt
		lp.secs += dt
	}
	lp.last = t
	return completed
}

func (lp *LoadProfile) closeSlot() bool {
	if lp.secs < loadProfileSlot.Seconds()/2 {
		return false
	}
	day := lp.slotStart.Local().Format(time.DateOnly)
	slots, ok := lp.Days[day]
	if !ok {
		slots = make([]float64, slotsPerDay())
		for i := range slots {
			slots[i] = -1
		}
		lp.Days[day] = slots
	}
	slots[slotOfDay(lp.slotStart)] = lp.sum / lp.secs
	lp.prune(lp.slotStart)
	return true
}

func (lp *LoadProfile) prune(now time.Time) {
	cutoff := now.Local().AddDate(0, 0, -loadProfileDays).Format(time.DateOnly)
	for day := range lp.Days {
		if day < cutoff {
			delete(lp.Days, day)
		}
	}
}

// Forecast returns the pct-th percentile of base load for t's slot of the day,
// over past days of the same kind (weekday or weekend), falling back to every
// day when there are fewer than three of that kind. ok is false with no history
// at all for the slot.
func (lp *LoadProfile) Forecast(t time.Time, pct float64) (w float64, ok bool) {
	slot := slotOfDay(t)
	weekend := isWeekend(t)
	var same, all []float64
	for day, slots := range lp.Days {
		v := slots[slot]
		if v < 0 {
			continue
		}
		all = append(all, v)
		if d, err := time.ParseInLocation(time.DateOnly, day, time.Local); err == nil && isWeekend(d) == weekend {
			same = append(same, v)
		}
	}
	vals := same
	if len(vals) < 3 {
		vals = all
	}
	if len(vals) == 0 {
		return 0, false
	}
	return percentile(vals, pct), true
}

func isWeekend(t time.Time) bool {
	wd := t.Local().Weekday()
	return wd == time.Saturday || wd == time.Sunday
}

// percentile interpolates linearly between order statistics.
func percentile(vals []float64, pct float64) float64 {
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	pos := clamp(pct/100, 0, 1) * float64(len(s)-1)
	lo := int(pos)
	if lo >= len(s)-1 {
		return s[len(s)-1]
	}
	return s[lo] + (s[lo+1]-s[lo])*(pos-float64(lo))
}

func loadProfilePath(dataDir string) string { return filepath.Join(dataDir, "load_profile.json") }

// loadLoadProfile reads the persisted profile; a missing or corrupt file gives
// an empty one, which the planner covers with a flat fallback.
func loadLoadProfile(path string) *LoadProfile {
	lp := newLoadProfile()
	data, err := os.ReadFile(path) //nolint:gosec // path from operator-set --data-dir/env
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("load profile: cannot read %s: %v", path, err) //nolint:gosec // operator-set path
		}
		return lp
	}
	if err := json.Unmarshal(data, lp); err != nil || lp.Days == nil {
		log.Printf("load profile: cannot parse %s: %v (starting empty)", path, err) //nolint:gosec // operator-set path
		return newLoadProfile()
	}
	for day, slots := range lp.Days {
		if len(slots) != slotsPerDay() {
			delete(lp.Days, day)
		}
	}
	return lp
}

// save writes the profile atomically (temp file + rename).
func (lp *LoadProfile) save(path string) {
	data, err := json.Marshal(lp)
	if err != nil {
		log.Printf("load profile: marshal: %v", err)
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("load profile: write %s: %v", tmp, err) //nolint:gosec // operator-set path
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("load profile: rename %s: %v", tmp, err) //nolint:gosec // operator-set path
	}
}
