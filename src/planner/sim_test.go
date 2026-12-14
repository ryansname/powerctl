package planner

import (
	"math/rand"
	"testing"

	"github.com/stretchr/testify/assert"
)

const tenMin = 1.0 / 6

// lossless strips the cable loss, standby draws and conversion losses so
// scenario tests can assert round numbers.
func lossless(p Params) Params {
	p.CableOhms = 0
	p.B3StandbyW, p.PWStandbyW, p.SiteLossW = 0, 0, 0
	p.Solar34Eff = 1
	p.B3ChargeEff, p.B3DischargeEff, p.PWChargeEff, p.PWDischargeEff = 1, 1, 1, 1
	return p
}

func half(p Params) State {
	return State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2}
}

func TestStep_NightMatchCoversTheGap(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Match}, Slot{B2W: 510, BaseLoadW: 1000})
	assert.InDelta(t, -490, f.MP2W, 1e-9)
	assert.Zero(t, f.ImportWh)
	assert.Zero(t, f.PWDischargeWh)
}

func TestStep_HalfAndMatchAbsorbOnlyWhatTheyreAllowed(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	sun := Slot{Solar1W: 2000, B2W: 510, BaseLoadW: 1000} // a break in the cloud: 1510W spare
	_, f := Step(p, half(p), Action{Mode: Match, AbsorbW: 3500}, sun)
	assert.InDelta(t, 1510, f.MP2W, 1e-9, "soaks it all")
	assert.Zero(t, f.PWChargeWh)
	assert.Zero(t, f.ExportWh)

	_, f = Step(p, half(p), Action{Mode: Half, AbsorbW: 1000}, sun)
	assert.InDelta(t, 1000, f.MP2W, 1e-9, "up to its level, the rest to PW2")
	assert.InDelta(t, 510*tenMin, f.PWChargeWh, 1e-9)

	_, f = Step(p, half(p), Action{Mode: Match}, sun)
	assert.Zero(t, f.MP2W, "absorbing nothing leaves the surplus to PW2")

	_, f = Step(p, half(p), Action{Mode: Match, AbsorbW: 3500}, Slot{Solar2W: 3000, BaseLoadW: 1000})
	assert.Zero(t, f.MP2W, "never pulls house-side surplus through the cable")
}

func TestStep_FixedDischargeAboveTheGapFillsPW2(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed, SetW: -1500}, Slot{BaseLoadW: 500})
	assert.InDelta(t, -1500, f.MP2W, 1e-9)
	assert.InDelta(t, 1000*tenMin, f.PWChargeWh, 1e-9)
	assert.Zero(t, f.ExportWh)
}

func TestStep_IdleLeavesTheGapToPW2(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed}, Slot{BaseLoadW: 1200})
	assert.Zero(t, f.MP2W)
	assert.InDelta(t, 1200*tenMin, f.PWDischargeWh, 1e-9)
}

func TestStep_PW2EmptyImports(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.PWWh = p.PWFloorWh
	_, f := Step(p, s, Action{Mode: Fixed}, Slot{BaseLoadW: 1200})
	assert.Zero(t, f.PWDischargeWh)
	assert.InDelta(t, 1200*tenMin, f.ImportWh, 1e-9)
}

func TestStep_SurplusFillsPW2BeforeExport(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed}, Slot{Solar2W: 3000, BaseLoadW: 1000})
	assert.InDelta(t, 2000*tenMin, f.PWChargeWh, 1e-9)
	assert.Zero(t, f.ExportWh)
}

func TestStep_ExportCappedThenCurtailed(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.PWWh = p.PWCapacityWh
	_, f := Step(p, s, Action{Mode: Fixed}, Slot{Solar2W: 7000, BaseLoadW: 500})
	assert.InDelta(t, p.ExportLimitW*tenMin, f.ExportWh, 1e-9)
	assert.InDelta(t, (6500-p.ExportLimitW)*tenMin, f.CurtailedWh, 1e-9) // 7000 solar − 500 load
}

func TestStep_ExportCapBacksOffDischargeFirst(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.PWWh = p.PWCapacityWh
	_, f := Step(p, s, Action{Mode: Fixed, SetW: -3500}, Slot{Solar2W: 5000, BaseLoadW: 500})
	assert.InDelta(t, p.ExportLimitW*tenMin, f.ExportWh, 1e-9)
	assert.InDelta(t, -(p.ExportLimitW - 4500), f.MP2W, 1e-9) // 5000 solar − 500 load leaves this much room
	assert.Zero(t, f.CurtailedWh)
}

func TestStep_CableExcessIsAbsorbed(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed, SetW: -3500}, Slot{Solar1W: 4000, B2W: 1000, BaseLoadW: 500})
	assert.InDelta(t, 500, f.MP2W, 1e-9)
}

func TestStep_CableExcessCurtailedWhenB3Full(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.B3Wh = p.B3CapacityWh
	_, f := Step(p, s, Action{Mode: Fixed}, Slot{Solar1W: 4000, B2W: 1000, BaseLoadW: 500})
	assert.Zero(t, f.MP2W)
	assert.InDelta(t, 500*tenMin, f.CurtailedWh, 1e-9)
}

func TestStep_ChargeOnlyFromPowerhouseGeneration(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed, SetW: 3500}, Slot{Solar1W: 1000, Solar2W: 4000, BaseLoadW: 500})
	assert.InDelta(t, 1000, f.MP2W, 1e-9)
}

func TestStep_ChargeOnlyFromSurplus(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed, SetW: 3500}, Slot{Solar1W: 3000, BaseLoadW: 2200})
	assert.InDelta(t, 800, f.MP2W, 1e-9)
	assert.Zero(t, f.PWDischargeWh)
	assert.Zero(t, f.ImportWh)
}

func TestStep_ChargeAtChosenLevel(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	_, f := Step(p, half(p), Action{Mode: Fixed, SetW: 1500}, Slot{Solar1W: 4000, BaseLoadW: 500})
	assert.InDelta(t, 1500, f.MP2W, 1e-9)
	assert.InDelta(t, 2000*tenMin, f.PWChargeWh, 1e-9)
}

func TestStep_GridDownShortfallIsUnserved(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.PWWh = p.PWFloorWh
	_, f := Step(p, s, Action{Mode: Fixed}, Slot{BaseLoadW: 1200, GridDown: true})
	assert.Zero(t, f.ImportWh)
	assert.InDelta(t, 1200*tenMin, f.UnservedWh, 1e-9)
}

func TestStep_GridDownSurplusIsCurtailed(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.PWWh = p.PWCapacityWh
	_, f := Step(p, s, Action{Mode: Fixed, SetW: -3500}, Slot{Solar2W: 3000, BaseLoadW: 500, GridDown: true})
	assert.Zero(t, f.ExportWh)
	assert.Zero(t, f.MP2W) // discharge backs off first
	assert.InDelta(t, 2500*tenMin, f.CurtailedWh, 1e-9)
}

func TestStep_FullB3PushesSolarOut(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.B3Wh = p.B3CapacityWh
	_, f := Step(p, s, Action{Mode: Fixed}, Slot{Solar34W: 2000, BaseLoadW: 500})
	assert.InDelta(t, -2000*p.B3DischargeEff, f.MP2W, 1e-9)
	assert.Zero(t, f.CurtailedWh)
}

func TestStep_B3AtFloorCannotDischarge(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.B3Wh = p.B3FloorWh
	next, f := Step(p, s, Action{Mode: Fixed, SetW: -3500}, Slot{BaseLoadW: 1000})
	assert.Zero(t, f.MP2W)
	assert.Equal(t, p.B3FloorWh, next.B3Wh)
}

func TestStep_CarStopsAtTarget(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.CarShortWh = 200
	next, f := Step(p, s, Action{Mode: Fixed, Car: Car16A}, Slot{CarPluggedIn: true})
	assert.InDelta(t, 200, f.CarWh, 1e-9)
	assert.InDelta(t, 0, next.CarShortWh, 1e-9)
}

func TestStep_CarNeedsPluggingIn(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.CarShortWh = 10000
	_, f := Step(p, s, Action{Mode: Fixed, Car: Car16A}, Slot{})
	assert.Zero(t, f.CarWh)
}

// With lossless conversion every Wh that enters the site must leave it or be
// stored, whatever the inputs, and nothing may leave its bounds.
func TestStep_ConservesEnergyAndRespectsLimits(t *testing.T) {
	p := DefaultParams(tenMin)
	p.B3ChargeEff, p.B3DischargeEff, p.PWChargeEff, p.PWDischargeEff = 1, 1, 1, 1
	p.Solar34Eff = 1
	r := rand.New(rand.NewSource(1)) //nolint:gosec // reproducible test inputs, not security
	for i := 0; i < 20000; i++ {
		s := State{
			B3Wh:       p.B3FloorWh + r.Float64()*(p.B3CapacityWh-p.B3FloorWh),
			PWWh:       p.PWFloorWh + r.Float64()*(p.PWCapacityWh-p.PWFloorWh),
			CarShortWh: r.Float64() * 20000,
		}
		switch r.Intn(4) {
		case 0:
			s.B3Wh = p.B3CapacityWh
		case 1:
			s.B3Wh = p.B3FloorWh
		case 2:
			s.PWWh = p.PWCapacityWh
		}
		x := Slot{
			Solar1W:      r.Float64() * 5000,
			Solar2W:      r.Float64() * 6000,
			Solar34W:     r.Float64() * 8000,
			B2W:          r.Float64() * 2295,
			BaseLoadW:    r.Float64() * 6000,
			CarPluggedIn: r.Intn(2) == 0,
			GridDown:     r.Intn(4) == 0,
		}
		lvl := Levels[r.Intn(len(Levels))]
		a := Action{
			Mode:    Mode(r.Intn(int(Exact))),
			SetW:    lvl * float64(r.Intn(3)-1),
			AbsorbW: lvl,
			Car:     CarMode(r.Intn(4)),
			PWForce: r.Intn(3) == 0,
			Miner:   Miner(r.Intn(3)),
		}

		next, f := Step(p, s, a, x)

		h := p.SlotHours
		in := (x.Solar1W+x.Solar2W+x.Solar34W+x.B2W)*h + f.ImportWh + f.UnservedWh
		out := (x.BaseLoadW)*h + f.CarWh + f.MinerWh + f.ExportWh + f.CurtailedWh + f.CableLossWh + f.StandbyWh +
			(next.B3Wh - s.B3Wh) + (next.PWWh - s.PWWh)
		assert.InDelta(t, in, out, 1e-6, "case %d: %+v %+v %+v", i, s, a, x)

		assert.LessOrEqual(t, next.B3Wh, p.B3CapacityWh+1e-6)
		assert.GreaterOrEqual(t, next.B3Wh, p.B3FloorWh-p.B3StandbyW*h-1e-6) // standby can dip below
		assert.LessOrEqual(t, next.PWWh, p.PWCapacityWh+1e-6)
		assert.GreaterOrEqual(t, next.PWWh, p.PWFloorWh-1e-6)
		assert.LessOrEqual(t, f.ExportWh, p.ExportLimitW*h+1e-6)
		assert.LessOrEqual(t, f.MP2W, p.B3MaxChargeW+1e-6)
		assert.GreaterOrEqual(t, f.MP2W, -p.B3MaxDischargeW-1e-6)
		if x.GridDown {
			assert.Zero(t, f.ImportWh)
			assert.Zero(t, f.ExportWh)
		}
		if f.MP2W > 0 && f.MP2W > max(0, x.Solar1W+x.B2W-p.CableLimitW)+1e-6 && f.CarDrawW == 0 && !a.PWForce {
			assert.InDelta(t, 0, f.PWDischargeWh, 1e-6, "voluntary charge drew on PW2")
			assert.InDelta(t, 0, f.ImportWh, 1e-6, "voluntary charge imported")
		}
		for _, v := range []float64{f.ImportWh, f.ExportWh, f.CurtailedWh, f.UnservedWh, f.PWChargeWh, f.PWDischargeWh} {
			assert.GreaterOrEqual(t, v, -1e-9)
		}
	}
}

// Excess takes what B3's charge leaves, and holds the charger's minimum when
// that falls short, drawing the rest from PW2.
func TestStep_CarExcessTakesWhatB3Leaves(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	s.CarShortWh = 30000
	x := Slot{Solar1W: 4000, BaseLoadW: 500, CarPluggedIn: true}
	_, f := Step(p, s, Action{Mode: Fixed, SetW: 1000, Car: CarExcess}, x)
	assert.InDelta(t, 2500, f.CarWh/p.SlotHours, 1)
	assert.Zero(t, f.CarDrawW)

	_, f = Step(p, s, Action{Mode: Fixed, SetW: 3000, Car: CarExcess}, x)
	assert.InDelta(t, p.CarMinW, f.CarWh/p.SlotHours, 1)
	assert.InDelta(t, p.CarMinW-500, f.CarDrawW, 1)
}

// Forced, PW2 covers the house and tops export up to the limit, after B3's
// discharge, down to the peak's floor; below it, it's back to self-consumption.
func TestStep_PWForceTopsExportUpToTheLimit(t *testing.T) {
	p := lossless(DefaultParams(tenMin))
	s := half(p)
	x := Slot{Solar2W: 1000, BaseLoadW: 500}
	_, f := Step(p, s, Action{Mode: Fixed, PWForce: true}, x)
	assert.InDelta(t, p.ExportLimitW, f.ExportWh/p.SlotHours, 1)
	assert.InDelta(t, p.ExportLimitW-500, f.PWDischargeWh/p.SlotHours, 1)

	_, f = Step(p, s, Action{Mode: Fixed, SetW: -2000, PWForce: true}, x)
	assert.InDelta(t, p.ExportLimitW, f.ExportWh/p.SlotHours, 1)
	assert.InDelta(t, p.ExportLimitW-2500, f.PWDischargeWh/p.SlotHours, 1, "B3 counts first")

	x.PWForceFloorWh = s.PWWh
	x.Solar2W = 2000
	_, f = Step(p, s, Action{Mode: Fixed, PWForce: true}, x)
	assert.Zero(t, f.PWDischargeWh, "budget spent")
	assert.Positive(t, f.PWChargeWh, "back to self-consumption")
}
