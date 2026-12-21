package planner

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testWeights() Weights {
	return Weights{
		CarGrid:         0.35, // the test horizon: 0.30 import, 0.10 export
		CarSolarHi:      0.25,
		CarSolarLo:      0.15,
		CarSpare:        0.08,
		PWWear:          0.02,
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

	assert.Positive(t, plan.Steps[0].Flows.MP2W, "charges at midday")
	assert.LessOrEqual(t, plan.Steps[12].Flows.MP2W, -3000.0, "sells hard in the evening")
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
	w.StorageValue = 0.30 // energy is precious, yet the lights win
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

func TestSolve_GridDownDropsAHeldPWForce(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.BaseLoadW = 500; x.PWPeak = true; x.GridDown = true })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh}
	prev := Action{Mode: Match, PWForce: true}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, &prev)

	for _, st := range plan.Steps {
		assert.False(t, st.Action.PWForce, "PW2 can't export off-grid")
	}
}

func TestSolve_CarTakesSurplusOverExport(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.Solar2W = 5000; x.BaseLoadW = 500; x.CarPluggedIn = true })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh, CarShortWh: 10000}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	assert.NotEqual(t, CarOff, plan.Steps[0].Action.Car)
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

func TestSolve_ExplainsTheMinerAgainstTheNextBestMode(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(i int, x *PlanSlot) {
		x.Solar2W, x.BaseLoadW, x.ExportPrice, x.MiningPrice = 5000, 500, 0.05, 0.60
		x.MinerDecision = i == 3
	})
	s0 := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	if assert.NotNil(t, plan.Miner) {
		assert.Equal(t, h[3].Start, plan.Miner.Start)
		assert.Equal(t, MinerStandard, plan.Miner.Chosen.Action.Miner)
		assert.NotEqual(t, MinerStandard, plan.Miner.Alt.Action.Miner)
		assert.Less(t, plan.Miner.Chosen.Total(), plan.Miner.Alt.Total())
		assert.Less(t, plan.Miner.Chosen.Mining, plan.Miner.Alt.Mining, "mining earns more")
	}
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

func TestSolve_ExplainsAgainstIdle(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1000 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	plan := Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, nil)

	assert.Equal(t, Action{Mode: Fixed}, plan.Idle.Action)
	assert.Less(t, plan.Chosen.Total(), plan.Idle.Total(), "idle would import")
}

func TestSolve_HoldsThePreviousChoiceWhenMarginal(t *testing.T) {
	p := DefaultParams(tenMin)
	// Exporting from B3 at a fixed level.
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW, x.ImportPrice, x.ExportPrice = 600, 0.40, 0.20 })
	s0 := State{B3Wh: p.B3CapacityWh * 0.6, PWWh: p.PWCapacityWh * 0.9}
	w := testWeights()
	fresh := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)
	require.Equal(t, Fixed, fresh.Chosen.Action.Mode)
	require.NotZero(t, fresh.Chosen.Action.SetW)

	// Prefer idling; within the margin it is kept, otherwise replaced.
	prev := Action{Mode: Fixed}
	w.HoldMargin = 100
	diff := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev).Chosen.Total() - fresh.Chosen.Total()

	w.HoldMargin = diff + 0.01
	held := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.True(t, held.Held)
	assert.Equal(t, prev, held.Steps[0].Action)
	assert.InDelta(t, fresh.Chosen.Total(), held.Better.Total(), 1e-9)

	w.HoldMargin = diff - 0.01
	replaced := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.False(t, replaced.Held)
	assert.Equal(t, fresh.Chosen.Action, replaced.Steps[0].Action)
}

func TestSolve_MovingToMatchIsNeverHeld(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW = 1000 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWFloorWh}
	w := testWeights()
	w.HoldMargin = 100
	prev := Action{Mode: Fixed, SetW: 1500}
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.False(t, plan.Held)
	assert.Contains(t, []Mode{Half, Match}, plan.Steps[0].Action.Mode)
}

func TestSolve_CatchesCloudBreaksWhenStorageIsShort(t *testing.T) {
	p := DefaultParams(tenMin)
	// Overcast: B3 carries the house, and tomorrow needs every kWh it can get.
	h := horizon(12, func(_ int, x *PlanSlot) { x.Solar1W, x.BaseLoadW = 300, 1200 })
	w := testWeights()
	w.StorageValue = 0.40
	low := State{B3Wh: p.B3FloorWh + 6000, PWWh: p.PWCapacityWh / 2}
	plan := Solve(p, w, DefaultGrid, h, low, MinerOff, nil)
	a := plan.Steps[0].Action
	assert.Contains(t, []Mode{Half, Match}, a.Mode)
	assert.Positive(t, a.AbsorbW, "a break in the cloud goes into B3")

	full := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh / 2}
	plan = Solve(p, w, DefaultGrid, h, full, MinerOff, nil)
	assert.Zero(t, plan.Steps[0].Action.AbsorbW, "B3 has no room to absorb into")
}

func TestSolve_NeverHoldsAChoiceThatIsNoLongerAllowed(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.BaseLoadW = 500 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2}
	w := testWeights()
	w.HoldMargin = 100
	prev := Action{Mode: Fixed, Car: Car16A} // car unplugged now
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	assert.Equal(t, CarOff, plan.Steps[0].Action.Car)
}

func TestSolve_HoldingB3DoesntPutOffTheCar(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.Solar2W = 5000; x.BaseLoadW = 500; x.CarPluggedIn = true })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh, CarShortWh: 10000}
	w := testWeights()
	w.HoldMargin = 100
	prev := Action{Mode: Fixed, SetW: 1500} // charging B3, car not started
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev)
	a := plan.Steps[0].Action
	assert.True(t, plan.Held)
	assert.Equal(t, prev.SetW, a.SetW, "B3 held")
	assert.NotEqual(t, CarOff, a.Car, "the car starts now, not next slot")
}

func TestSolve_SoaksSolar1IntoB3RatherThanThrottle(t *testing.T) {
	p := DefaultParams(tenMin)
	// PW2 full and 6.5kW spare: 1.5kW over the export ceiling would be throttled.
	h := horizon(12, func(_ int, x *PlanSlot) { x.Solar1W, x.Solar2W, x.BaseLoadW = 3000, 4000, 500 })
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh}
	w := testWeights()
	w.StorageValue = 0.12 // stored energy is worth less than selling it, but more than throwing it away
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)

	for _, st := range plan.Steps {
		assert.GreaterOrEqual(t, st.Flows.MP2W, 1500.0-1e-6, "charges at least what would be throttled")
		assert.InDelta(t, 0, st.Flows.CurtailedWh, 1e-6)
	}
}

// The longest horizon (just after midnight to 06:00 three days on) with the car
// plugged in: the worst case the replanning interval has to cover.
func BenchmarkSolve78h(b *testing.B) {
	p := DefaultParams(tenMin)
	h := horizon(468, func(i int, x *PlanSlot) {
		hour := x.Start.Hour()
		x.BaseLoadW = 1000
		if hour >= 7 && hour < 19 {
			x.Solar1W, x.Solar2W, x.Solar34W = 3000, 3000, 4000
		}
		x.CarPluggedIn = true
		x.MinerDecision = hour%12 == 9 && x.Start.Minute() == 0
		x.PWPeak = hour >= 7 && hour < 11 || hour >= 17 && hour < 21 // every day: the worst case
	})
	s0 := State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2, CarShortWh: 20000}
	w := testWeights()
	for b.Loop() {
		Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)
	}
}

// carStops counts the steps where the car goes from charging to off.
func carStops(steps []PlanStep) int {
	n := 0
	for i := 1; i < len(steps); i++ {
		if steps[i-1].Action.Car != CarOff && steps[i].Action.Car == CarOff {
			n++
		}
	}
	return n
}

// A 20-minute cloud in a sunny afternoon: free to stop, the car pauses for it;
// with a stop cost it rides through on 8A or 16A.
func TestSolve_CarStopCostRidesThroughACloud(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(i int, x *PlanSlot) {
		x.Solar2W, x.BaseLoadW, x.CarPluggedIn = 5000, 500, true
		x.ImportPrice = 0.40
		if i == 4 || i == 5 {
			x.Solar2W = 0
		}
	})
	s0 := State{B3Wh: p.B3FloorWh, PWWh: p.PWFloorWh, CarShortWh: 30000}
	prev := Action{Mode: Fixed, Car: Car8A} // the planner already had it on
	w := testWeights()
	w.CarStop = 0
	assert.Positive(t, carStops(Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev).Steps))
	w.CarStop = 1
	assert.Zero(t, carStops(Solve(p, w, DefaultGrid, h, s0, MinerOff, &prev).Steps))
}

// A car that started by itself, at night, can be stopped for free.
func TestSolve_ACarThatStartedByItselfGetsAFreeStop(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(6, func(_ int, x *PlanSlot) { x.BaseLoadW, x.CarPluggedIn, x.ImportPrice = 500, true, 0.40 })
	s0 := State{B3Wh: p.B3FloorWh, PWWh: p.PWFloorWh, CarShortWh: 30000}
	w := testWeights()
	w.CarStop = 100
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)
	assert.Equal(t, CarOff, plan.Steps[0].Action.Car)
	assert.Zero(t, plan.Chosen.CarStop)
}

// changes counts the steps where what B3 is told to do changes to a Fixed level.
func changes(steps []PlanStep) int {
	n := 0
	for i := 1; i < len(steps); i++ {
		a, b := steps[i-1].Action, steps[i].Action
		if b.Mode == Fixed && (a.Mode != b.Mode || a.SetW != b.SetW) {
			n++
		}
	}
	return n
}

func TestSolve_HoldMarginSteadiesEverySlot(t *testing.T) {
	p := DefaultParams(tenMin)
	// Exporting from B3 through an evening of wobbly load and a stepped export
	// price: free to change, the discharge level blips from slot to slot.
	h := horizon(72, func(i int, x *PlanSlot) {
		x.BaseLoadW = 600 + 300*math.Sin(float64(i))
		x.ImportPrice = 0.40
		x.ExportPrice = 0.14 + 0.10*float64(i%12)/12
	})
	s0 := State{B3Wh: p.B3CapacityWh * 0.6, PWWh: p.PWCapacityWh * 0.9}
	w := testWeights()
	w.HoldMargin = 0
	free := changes(Solve(p, w, DefaultGrid, h, s0, MinerOff, nil).Steps)
	w.HoldMargin = 0.05
	held := changes(Solve(p, w, DefaultGrid, h, s0, MinerOff, nil).Steps)
	assert.Less(t, held, free)
}

// A full PW2 before a well-paid 4h peak, with a sunny afternoon after to
// refill it. Its 5.5kWh budget lasts under 3h alongside B3, and once spent PW2
// soaks up B3's export, so forcing starts late and runs to the end.
func TestSolve_ForcesPW2LateInAPeakWhenItPays(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(48, func(i int, x *PlanSlot) {
		x.BaseLoadW = 500
		if i < 24 {
			x.PWPeak, x.ExportPrice = true, 0.30
			x.PWForceFloorWh = p.PWCapacityWh - 5500
		} else {
			x.Solar2W = 4000 // refills PW2, all of it sellable otherwise
		}
	})
	s0 := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	w := testWeights()
	w.StorageValue = 0.14 // as in production: what's left could at least be sold
	plan := Solve(p, w, DefaultGrid, h, s0, MinerOff, nil)
	first := slices.IndexFunc(plan.Steps, func(st PlanStep) bool { return st.Action.PWForce })
	assert.GreaterOrEqual(t, first, 3, "not from the start")
	for i, st := range plan.Steps {
		assert.Equal(t, i >= first && i < 24, st.Action.PWForce, st.Start)
	}

	// At 0.10 export there's no point.
	for i := range 24 {
		h[i].ExportPrice = 0.10
	}
	for _, st := range Solve(p, w, DefaultGrid, h, s0, MinerOff, nil).Steps {
		assert.False(t, st.Action.PWForce, st.Start)
	}
}

// Once forcing has started it holds to the end of the peak, even when it no
// longer pays.
func TestSolve_ForcingHoldsToTheEndOfThePeak(t *testing.T) {
	p := DefaultParams(tenMin)
	h := horizon(12, func(i int, x *PlanSlot) {
		x.BaseLoadW, x.PWPeak, x.ExportPrice = 500, i < 6, 0.05
	})
	s0 := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	prev := Action{Mode: Match, PWForce: true}
	for i, st := range Solve(p, testWeights(), DefaultGrid, h, s0, MinerOff, &prev).Steps {
		assert.Equal(t, i < 6, st.Action.PWForce, st.Start)
	}
}

// A kWh into the car is worth less the fuller it is: at night power a car at
// 20% (worth $0.48/kWh) charges, one at 80% ($0.12/kWh) waits.
// The car's three bands at the site's prices: it buys at the night rate only
// when low, takes surplus over selling until the spare band, and in that band
// only takes what can't be sold.
func TestSolve_CarValueBands(t *testing.T) {
	p := DefaultParams(tenMin)
	w := testWeights()
	w.CarGrid, w.CarSolarHi, w.CarSolarLo, w.CarSpare = 0.24, 0.19, 0.15, 0.13
	w.CarStop, w.StorageValue = 0, 0.14
	night := horizon(12, func(_ int, x *PlanSlot) { x.BaseLoadW, x.ImportPrice, x.CarPluggedIn = 500, 0.22, true })
	sunny := horizon(12, func(_ int, x *PlanSlot) {
		x.Solar2W, x.BaseLoadW, x.ExportPrice, x.CarPluggedIn = 4000, 500, 0.14, true
	})
	curtailing := horizon(12, func(_ int, x *PlanSlot) {
		x.Solar2W, x.BaseLoadW, x.ExportPrice, x.CarPluggedIn = 9000, 500, 0.14, true
	})
	empty := State{B3Wh: p.B3FloorWh, PWWh: p.PWFloorWh}
	full := State{B3Wh: p.B3CapacityWh, PWWh: p.PWCapacityWh}
	carWh := func(h []PlanSlot, s0 State, soc float64) float64 {
		s0.CarShortWh = (1 - soc) * p.CarCapacityWh
		wh := 0.0
		for _, st := range Solve(p, w, DefaultGrid, h, s0, MinerOff, nil).Steps {
			wh += st.Flows.CarWh
		}
		return wh
	}
	assert.Positive(t, carWh(night, empty, 0.10), "low: buys at the night rate")
	assert.Zero(t, carWh(night, empty, 0.50), "not low: doesn't buy")
	long := horizon(72, func(_ int, x *PlanSlot) { x.BaseLoadW, x.ImportPrice, x.CarPluggedIn = 1500, 0.22, true })
	short := State{B3Wh: p.B3FloorWh + 10000, PWWh: p.PWFloorWh}
	assert.Zero(t, carWh(long, short, 0.50), "nor move B3 into it, to buy for the house later")
	assert.Positive(t, carWh(night, full, 0.50), "but B3 that would only be sold goes in")
	assert.Positive(t, carWh(sunny, full, 0.50), "takes surplus over selling it")
	assert.Zero(t, carWh(sunny, full, 0.95), "spare band: sells what it can")
	assert.Positive(t, carWh(curtailing, full, 0.95), "spare band: takes what can't be sold")
}

func TestCarValue_IntegratesTheBands(t *testing.T) {
	p := DefaultParams(tenMin)
	w := Weights{CarGrid: 0.24, CarSolarHi: 0.19, CarSolarLo: 0.15, CarSpare: 0.13}
	s := &solver{p: p, w: w}
	whole := s.carValue(State{CarShortWh: p.CarLimitWh}, p.CarCapacityWh)
	want := 75 * (0.2*0.24 + 0.7*(0.19+0.15)/2 + 0.1*0.13/2)
	assert.InDelta(t, want, whole, 1e-9)
	inA := s.carValue(State{CarShortWh: 0.9 * p.CarCapacityWh}, 1000) // 10%→11.3%
	assert.InDelta(t, 0.24, inA, 1e-9)
}

func TestCarAxis_FixedPointsFromTheCarUp(t *testing.T) {
	p := DefaultParams(tenMin) // A 20%, B 90%
	kWh := func(pts []float64) []float64 {
		out := make([]float64, len(pts))
		for i, v := range pts {
			out[i] = math.Round(v) / 1000
		}
		return out
	}
	// The car, then 20% 37.5% 55% 72.5% 90% 95% 100% above it, as shortfalls
	// of a 75 kWh car.
	assert.Equal(t, []float64{0, 3.75, 7.5, 20.625, 33.75, 46.875, 60, 67.5}, kWh(carAxis(p, 67500)), "at 10%")
	assert.Equal(t, []float64{0, 3.75, 7.5, 20.625, 30}, kWh(carAxis(p, 30000)), "at 60%")
	p.CarLimitWh = 0.8 * p.CarCapacityWh
	assert.Equal(t, []float64{0, 5.625, 10}, kWh(carAxis(p, 10000)), "limit 80%, at ~67%: 72.5% and the limit")
}

func TestSolve_StoppingInTheSpareBandIsFree(t *testing.T) {
	p := DefaultParams(tenMin)
	s := &solver{p: p, w: testWeights()}
	assert.True(t, s.carStopCharged(State{CarShortWh: 0.5 * p.CarCapacityWh}))
	assert.False(t, s.carStopCharged(State{CarShortWh: 0.05 * p.CarCapacityWh}))
}
