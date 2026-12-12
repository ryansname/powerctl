package planner

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// b2Slots builds n slots from start; solar5 and solar1 cover the leading slots
// and are zero after.
func b2Slots(start time.Time, n int, solar5, solar1 []float64) []B2Slot {
	slots := make([]B2Slot, n)
	for i := range slots {
		slots[i].Start = start.Add(time.Duration(i) * 10 * time.Minute)
		if i < len(solar5) {
			slots[i].Solar5W = solar5[i]
		}
		if i < len(solar1) {
			slots[i].Solar1W = solar1[i]
		}
	}
	return slots
}

func at(hour int) time.Time {
	return time.Date(2026, 12, 12, hour, 0, 0, 0, time.Local)
}

func TestB2Trajectory_NightRunsBaselinePair(t *testing.T) {
	p := DefaultB2Params(tenMin, 4750)
	out, _ := B2Trajectory(p, 3000, b2Slots(at(22), 3, nil, nil))
	for _, w := range out {
		assert.InDelta(t, 510, w, 1e-9)
	}
}

func TestB2Trajectory_StopsAtFloor(t *testing.T) {
	p := DefaultB2Params(tenMin, 4750)
	out, stored := B2Trajectory(p, p.FloorWh+50, b2Slots(at(22), 3, nil, nil))
	assert.InDelta(t, 50*p.Eff/tenMin, out[0], 1e-9)
	assert.Zero(t, out[1])
	assert.InDelta(t, p.FloorWh, stored[1], 1e-9)
}

func TestB2Trajectory_FullInvertsAllSolar(t *testing.T) {
	p := DefaultB2Params(tenMin, 4750)
	solar := []float64{1500, 1500}
	out, stored := B2Trajectory(p, p.CapacityWh, b2Slots(at(12), 2, solar, nil))
	assert.InDelta(t, 1500*p.Eff, out[0], 1e-9)
	assert.InDelta(t, p.CapacityWh, stored[1], 1e-9)
}

func TestB2Trajectory_PacesExcessToFullAtSolarEnd(t *testing.T) {
	p := DefaultB2Params(tenMin, 4750)
	// 10:00-14:00 at 1kW is 4kWh of Solar 5 into a B2 with 2kWh of room.
	n := 30
	solar := make([]float64, n)
	for i := 0; i < 24; i++ {
		solar[i] = 1000
	}
	out, stored := B2Trajectory(p, p.CapacityWh-2000, b2Slots(at(10), n, solar, nil))
	assert.InDelta(t, 2000.0/4*p.Eff, out[0], 1e-6)
	assert.InDelta(t, p.CapacityWh, stored[24], 1)
}

func TestB2Trajectory_LeavesCableForSolar1(t *testing.T) {
	p := DefaultB2Params(tenMin, 4750)
	solar1 := []float64{4200}
	out, _ := B2Trajectory(p, 3000, b2Slots(at(22), 1, nil, solar1))
	assert.InDelta(t, 300, out[0], 1e-9)
}
