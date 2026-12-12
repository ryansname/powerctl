package planner

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func testWeights() Weights {
	return Weights{
		CarValue:        0.25,
		PWWear:          0.02,
		PWHighPen:       0.01,
		PWHighFrac:      0.95,
		Unserved:        10,
		MinerTransition: 0.5,
		MinerHurdle:     0.5,
	}
}

// horizon builds n ten-minute slots from 12:00 at 0.30 import / 0.10 export,
// then lets set adjust each one.
func horizon(n int, set func(i int, x *PlanSlot)) []PlanSlot {
	h := make([]PlanSlot, n)
	start := time.Date(2026, 12, 12, 12, 0, 0, 0, time.Local)
	for i := range h {
		h[i] = PlanSlot{Start: start.Add(time.Duration(i) * 10 * time.Minute), ImportPrice: 0.30, ExportPrice: 0.10, MiningPrice: 0.05}
		if set != nil {
			set(i, &h[i])
		}
	}
	return h
}

func TestSolve_StoresMiddaySurplusToSellInTheEvening(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(24, func(i int, x *PlanSlot) {
		x.BaseLoadW = 500
		if i < 12 {
			x.Solar1W, x.ExportPrice = 4000, 0.05
		} else {
			x.ExportPrice = 0.40
		}
	})
	// B3 nearly empty, so midday energy is scarce for the evening.
	s0 := State{B3Wh: p.B3FloorWh + 2000, PWWh: p.PWCapacityWh}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	assert.Equal(t, Charge, plan.Steps[0].Action.Mode)
	assert.Equal(t, DischargeMax, plan.Steps[12].Action.Mode)
	assert.Positive(t, plan.Steps[12].Flows.ExportWh)
}

func TestSolve_CoversTheNightFromB3RatherThanImporting(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1000 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	for _, st := range plan.Steps {
		assert.Zero(t, st.Flows.ImportWh)
	}
}

func TestSolve_GridDownKeepsTheHouseLit(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1500; x.GridDown = true })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	w := testWeights()
	w.StorageTomorrow, w.TomorrowShortfallWh = 0.30, 50000 // energy is precious, yet the lights win
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)

	for _, st := range plan.Steps {
		assert.InDelta(t, 0, st.Flows.UnservedWh, 1e-6)
	}
}

func TestSolve_GridDownStopsTheMiner(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(i int, x *PlanSlot) { x.BaseLoadW = 500; x.GridDown = i < 3 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerStandard, nil)

	for _, st := range plan.Steps {
		assert.Equal(t, MinerOff, st.Action.Miner, "stays off until a decision point")
	}
}

func TestSolve_CarTakesSurplusOverExport(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.Solar2W = 5000; x.BaseLoadW = 500; x.CarPluggedIn = true })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh, CarShortWh: 10000}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	assert.True(t, plan.Steps[0].Action.Car)
}

func TestSolve_MinerNeedsAClearWin(t *testing.T) {
	p := DefaultParams(tenMin)
	mining := func(price float64) []PlanSlot {
		return horizon(12, func(i int, x *PlanSlot) {
			x.Solar2W, x.BaseLoadW, x.ExportPrice, x.MiningPrice = 5000, 500, 0.05, price
			x.MinerDecision = i == 0
		})
	}
	s0 := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	w := testWeights()

	// Barely beats exporting.
	assert.Equal(t, MinerOff, Solve(p, w, DefaultGrid, mining(0.06), s0, MinerOff, nil).Steps[0].Action.Miner)
	assert.NotEqual(t, MinerOff, Solve(p, w, DefaultGrid, mining(0.60), s0, MinerOff, nil).Steps[0].Action.Miner)
}

func TestSolve_MinerHoldsBetweenDecisionPoints(t *testing.T) {
	p := DefaultParams(tenMin)
	w := testWeights()
	h := horizon(12, func(_ int, x *PlanSlot) { x.Solar2W, x.BaseLoadW, x.MiningPrice = 5000, 500, 0.60 })
	s0 := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)

	for _, st := range plan.Steps {
		assert.Equal(t, MinerOff, st.Action.Miner)
	}
}

func TestSolve_ExplainsAgainstADifferentMode(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1000 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	assert.NotEqual(t, plan.Chosen.Action.Mode, plan.RunnerUp.Action.Mode)
	assert.LessOrEqual(t, plan.Chosen.Total(), plan.RunnerUp.Total())
}

func TestSolve_HoldsThePreviousChoiceWhenMarginal(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1000 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	w := testWeights()
	fresh := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)

	// Prefer the runner-up; within the margin it is kept, otherwise replaced.
	prev := fresh.RunnerUp.Action
	diff := fresh.RunnerUp.Total() - fresh.Chosen.Total()

	w.HoldMargin = diff + 0.01
	held := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.True(t, held.Held)
	assert.Equal(t, prev, held.Steps[0].Action)
	assert.Equal(t, fresh.Chosen.Action, held.RunnerUp.Action)

	w.HoldMargin = diff - 0.01
	replaced := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.False(t, replaced.Held)
	assert.Equal(t, fresh.Chosen.Action, replaced.Steps[0].Action)
}

func TestSolve_NeverHoldsAChoiceThatIsNoLongerAllowed(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.BaseLoadW = 500 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2}
	w := testWeights()
	w.HoldMargin = 100
	prev := Action{Mode: Idle, Car: true} // car unplugged now
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.False(t, plan.Held)
	assert.False(t, plan.Steps[0].Action.Car)
}

func TestSolve_SoaksSolar1IntoB3RatherThanThrottle(t *testing.T) {
	p := DefaultParams(tenMin)
	// PW2 full and 6.5kW spare: 1.5kW over the export ceiling would be throttled.
	h := horizon(12, func(_ int, x *PlanSlot) { x.Solar1W, x.Solar2W, x.BaseLoadW = 3000, 4000, 500 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh}
	w := testWeights()
	w.StorageBeyond = 0.12 // stored energy is worth less than selling it, but more than throwing it away
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)

	for _, st := range plan.Steps {
		assert.Equal(t, Charge, st.Action.Mode)
		assert.GreaterOrEqual(t, st.Flows.MP2W, 1500.0-1e-6, "charges at least what would be throttled")
		assert.InDelta(t, 0, st.Flows.CurtailedWh, 1e-6)
	}
}

// A full 48h horizon with the car plugged in: the worst case the replanning
// interval has to cover.
func BenchmarkSolve48h(b *testing.B) {
	p := DefaultParams(tenMin)
	h := horizon(288, func(i int, x *PlanSlot) {
		hour := x.Start.Hour()
		x.BaseLoadW = 1000
		if hour >= 7 && hour < 19 {
			x.Solar1W, x.Solar2W, x.Solar34W = 3000, 3000, 4000
		}
		x.CarPluggedIn = true
		x.MinerDecision = hour%12 == 9 && x.Start.Minute() == 0
	})
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2, CarShortWh: 20000}
	w := testWeights()
	for b.Loop() {
		Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)
	}
}
