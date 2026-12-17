// Package planner holds the slow strategy layer: an energy-bookkeeping
// simulation of the site and, built on it, the horizon planner. It is pure —
// no MQTT, no clock — so it can be driven from live state, HA history or tests.
// See docs/strategy-planner.md.
package planner

import "math"

// Mode is how the planner asks the Multiplus to behave for a slot. The fast
// layer turns it into a setpoint each reading; here it is resolved once per slot.
type Mode int

const (
	// Fixed holds Action.SetW: positive charges (from surplus only, so never at
	// PW2's or the grid's expense), negative discharges, 0 is idle. A discharge
	// above the house gap fills PW2, then exports.
	Fixed Mode = iota
	// Half and Match follow the house gap when it's short, covering half or all
	// of it; with a surplus they charge up to Action.AbsorbW (0: leave it to PW2).
	Half
	Match
	// Exact replays a recorded Multiplus power (Action.MP2W). Validation only;
	// the planner never chooses it.
	Exact
)

func (m Mode) String() string {
	return [...]string{"Fixed", "Half", "Match", "Exact"}[m]
}

// Levels are the rates the planner chooses between, for fixed charge and
// discharge and for what Half and Match absorb from a surplus. A charge level is
// capped to the live surplus, so it only says how much of it B3 may take.
var Levels = []float64{500, 1000, 1500, 2000, 2500, 3000, 3500}

// CarMode is how the car charges for a slot. The charger steps in amps, 6A to
// 16A at a nominal 240V.
type CarMode int

const (
	CarOff CarMode = iota
	// CarExcess takes the surplus the Multiplus leaves (after whatever B3 is told
	// to charge), within the charger's range. Below its minimum it still draws
	// the minimum, from PW2 or the grid; the planner only offers it where the
	// slot's surplus covers that.
	CarExcess
	Car8A
	Car16A
)

func (c CarMode) String() string {
	return [...]string{"off", "excess", "8A", "16A"}[c]
}

// Miner is the miner work mode. Its draw is constant per mode.
type Miner int

const (
	MinerOff Miner = iota
	MinerEco
	MinerStandard
)

func (m Miner) String() string {
	return [...]string{"Off", "Eco", "Standard"}[m]
}

// Params are the fixed physical facts of the site.
type Params struct {
	SlotHours float64

	B3CapacityWh    float64
	B3FloorWh       float64
	B3MaxChargeW    float64 // AC
	B3MaxDischargeW float64 // AC
	B3ChargeEff     float64 // DC stored per AC watt in
	B3DischargeEff  float64 // AC out per DC watt drawn
	Solar34Eff      float64 // DC into B3 per watt of Solar 3+4 reported
	B3StandbyW      float64 // DC, drawn whatever the Multiplus does

	PWCapacityWh   float64
	PWFloorWh      float64
	PWMaxW         float64
	PWChargeEff    float64
	PWDischargeEff float64
	PWStandbyW     float64 // AC, carried by PW2 like any other load
	// PWReserveWh is PW2's floor while forced to discharge: starting a
	// discharge nudges the backup reserve to 21–22%.
	PWReserveWh float64

	CableLimitW  float64 // Solar 1 + B2 inverters + Multiplus discharge
	CableOhms    float64 // powerhouse cable resistance; loss is (P/V)²R
	CableVolts   float64
	SiteLossW    float64 // house-side draw no meter sees
	ExportLimitW float64 // whole site, at the grid meter

	// Car charger rates; the voltage swings, so these are nominal figures.
	CarMinW float64    // 6A, the least the charger draws while on
	CarLowW float64    // 8A
	CarMaxW float64    // 16A
	// The car holds CarCapacityWh when full and CarLimitWh at its charge limit,
	// where CarShortWh reaches 0. They set where it is on Weights.CarValue's line.
	CarCapacityWh float64
	CarLimitWh    float64
	MinerW  [3]float64 // indexed by Miner
}

// DefaultParams returns the site as configured today. Efficiencies and standby
// draws were fitted from 60 days of HA history (Oct-Dec 2026): B3 against its
// measured DC power (±38W per 10-min slot), PW2 against its SOC over 6h windows
// (±0.1kWh). The cable loss and the unmetered site loss came from the house
// energy balance. B3's SOC reading is not used — it misbehaves around 30% and 10%.
func DefaultParams(slotHours float64) Params {
	return Params{
		SlotHours:       slotHours,
		B3CapacityWh:    3 * 14500,
		B3FloorWh:       0.10 * 3 * 14500,
		B3MaxChargeW:    3500,
		B3MaxDischargeW: 3500, // rated 5kW, but in practice it tops out around 3.5kW
		B3ChargeEff:     0.936,
		B3DischargeEff:  0.937,
		Solar34Eff:      0.96,
		B3StandbyW:      19,
		PWCapacityWh:    13500,
		PWFloorWh:       0.10 * 13500,
		PWMaxW:          5000,
		PWChargeEff:     0.99,
		PWDischargeEff:  0.94,
		PWStandbyW:      36,
		PWReserveWh:     0.22 * 13500,
		CableLimitW:     4500,
		CableOhms:       0.77,
		CableVolts:      240,
		SiteLossW:       56,
		// Not a set limit: the Primo's grid-voltage power reduction throttles Solar 2,
		// and it starts anywhere from ~3kW to ~5kW export depending on the grid.
		// ~5kW is where export tops out (p99 5.19kW over 60 days), so it's optimistic
		// on high-voltage days.
		ExportLimitW: 5000,
		CarMinW:      6 * 240,
		CarLowW:      8 * 240,
		CarMaxW:      16 * 240,
		CarCapacityWh: 75000,
		CarLimitWh:    75000,
		MinerW:       [3]float64{0, 850, 1350},
	}
}

// State is what carries from one slot to the next.
type State struct {
	B3Wh       float64
	PWWh       float64
	CarShortWh float64 // energy the car still wants
}

// Slot is the exogenous input for one slot, as average power over it.
type Slot struct {
	Solar1W      float64 // powerhouse AC, shares the cable
	Solar2W      float64 // house-side AC
	Solar34W     float64 // DC into B3
	B2W          float64 // B2 inverter AC output, from B2Trajectory
	BaseLoadW    float64 // house load excluding miner and car
	CarPluggedIn bool
	// PWForceFloorWh is where a forced PW2 discharge stops this slot (never
	// below PWReserveWh): the peak's energy budget below where PW2 started it.
	PWForceFloorWh float64
	// GridDown: PW2 forms the grid. Nothing can be imported — a shortfall PW2
	// can't cover is unserved (the house goes dark) — and nothing exported, so a
	// surplus PW2 can't absorb is curtailed by the frequency shift.
	GridDown bool
	// Hours is how long the slot lasts; 0 means Params.SlotHours. Slots far out
	// are longer: they only steer the near ones, so coarse is enough.
	Hours float64
}

// hours is the slot's length in hours.
func (x Slot) hours(p Params) float64 {
	if x.Hours > 0 {
		return x.Hours
	}
	return p.SlotHours
}

// Action is the planner's choice for one slot.
type Action struct {
	Mode    Mode
	SetW    float64 // Fixed only: + charge, − discharge, a Levels value or 0
	AbsorbW float64 // Half and Match only: charge cap with a surplus, a Levels value or 0
	MP2W    float64 // Exact only
	Car     CarMode
	Miner   Miner
	// PWForce forces PW2 to discharge: it covers the house, then tops export
	// up to the export limit (generation and B3 count first), and doesn't
	// charge. No effect while the grid is down.
	PWForce bool
}

// Flows are the energies moved during one slot, in Wh. Costs are computed
// from these; the simulation itself knows nothing about prices.
type Flows struct {
	ImportWh      float64
	ExportWh      float64
	CurtailedWh   float64 // solar thrown away (MPPT throttle, frequency shift)
	UnservedWh    float64 // load that went dark, grid down only
	StandbyWh     float64 // B3 (DC) and PW2 standby, and the unmetered site loss
	CableLossWh   float64
	CarWh         float64
	CarDrawW      float64 // CarExcess: car power the surplus didn't cover
	MinerWh       float64
	PWChargeWh    float64 // AC
	PWDischargeWh float64 // AC
	MP2W          float64 // average Multiplus AC power, + charging, − discharging
}

// Step advances the site one slot. Order of precedence, matching the fast layer:
// the cable and B3 limits bound the Multiplus first, PW2 then absorbs or covers
// what the house is left with, and only then does the grid see anything.
func Step(p Params, s State, a Action, x Slot) (State, Flows) {
	h := x.hours(p)
	var f Flows

	car := 0.0
	charging := a.Car != CarOff && x.CarPluggedIn && s.CarShortWh > 0
	if charging {
		switch a.Car {
		case Car8A:
			car = min(p.CarLowW, s.CarShortWh/h)
		case Car16A:
			car = min(p.CarMaxW, s.CarShortWh/h)
		}
	}
	miner := p.MinerW[a.Miner]
	load := x.BaseLoadW + miner + car + p.PWStandbyW + p.SiteLossW
	solar34 := x.Solar34W*p.Solar34Eff - p.B3StandbyW // net DC into B3 before the Multiplus

	// Powerhouse generation on the cable side. Above the cable limit the
	// Multiplus must absorb the excess; whatever it can't take is curtailed.
	solar1 := x.Solar1W
	phGen := solar1 + x.B2W
	forcedCharge := max(0, phGen-p.CableLimitW)

	// The Multiplus target from the mode, before any limits. The gap is what the
	// powerhouse end must add to cover the house, including the cable loss.
	gap := p.cableNeeded(load-x.Solar2W) - phGen
	var mp2 float64 // + charge, − discharge, AC
	switch a.Mode {
	case Fixed:
		mp2 = a.SetW
		if mp2 > 0 {
			// Surplus only: charging must never make PW2 discharge or the grid import.
			mp2 = min(mp2, max(0, -gap))
		}
	case Half, Match:
		switch {
		case gap <= 0:
			mp2 = min(a.AbsorbW, -gap)
		case a.Mode == Half:
			mp2 = -gap / 2
		default:
			mp2 = -gap
		}
	case Exact:
		mp2 = a.MP2W
	}

	// Charging only from powerhouse generation, never through the cable from the
	// house side; discharge only within the cable headroom. These are control
	// policy, so a replay of what actually happened skips them.
	if a.Mode != Exact {
		mp2 = min(mp2, p.B3MaxChargeW, phGen)
		mp2 = max(mp2, -p.B3MaxDischargeW, -max(0, p.CableLimitW-phGen))
		if forcedCharge > 0 {
			mp2 = max(mp2, forcedCharge)
		}
	}

	// B3 DC balance. Over capacity, back off charging, then push the surplus out
	// through the Multiplus (the CCL/CVL overflow) within the cable headroom;
	// what is still left is curtailed at the end. Under the floor, back off
	// discharge. Backing off a forced charge is fine: Solar 1 is curtailed instead.
	b3Room := (p.B3CapacityWh - s.B3Wh) / h // W of DC room
	b3Avail := (s.B3Wh - p.B3FloorWh) / h   // W of DC above the floor
	dcNet := func(mp2 float64) float64 {
		if mp2 >= 0 {
			return solar34 + mp2*p.B3ChargeEff
		}
		return solar34 + mp2/p.B3DischargeEff
	}
	if over := dcNet(mp2) - b3Room; over > 0 {
		if mp2 > 0 {
			cut := min(mp2, over/p.B3ChargeEff)
			mp2 -= cut
			over -= cut * p.B3ChargeEff
		}
		if over > 0 {
			headroom := max(0, p.CableLimitW-phGen)
			push := min(over*p.B3DischargeEff, headroom+mp2, p.B3MaxDischargeW+mp2)
			push = max(0, push)
			mp2 -= push
		}
	}
	if under := -dcNet(mp2) - b3Avail; under > 0 && mp2 < 0 {
		mp2 = min(0, mp2+under*p.B3DischargeEff)
	}

	// The cable excess the Multiplus couldn't absorb is curtailed at Solar 1.
	if left := forcedCharge - max(0, mp2); left > 0 {
		cut := min(left, solar1)
		solar1 -= cut
		f.CurtailedWh += cut * h
	}

	// House balance. PW2 is passive: it covers a shortfall down to its floor and
	// absorbs a surplus up to full before anything is exported. Forced, it
	// discharges to its own floor to bring export up to the limit instead.
	cable := solar1 + x.B2W - mp2
	if p.CableVolts > 0 {
		amps := cable / p.CableVolts
		loss := amps * amps * p.CableOhms
		f.CableLossWh = loss * h
		if cable >= 0 {
			cable -= loss
		} else {
			cable += loss
		}
	}
	net := load - x.Solar2W - cable // + shortfall, − surplus
	if charging && a.Car == CarExcess {
		car = min(s.CarShortWh/h, max(p.CarMinW, min(p.CarMaxW, -net)))
		f.CarDrawW = max(0, car+net)
		net += car
	}
	pw := s.PWWh
	// Forced only while above the peak's floor; there the vote drops and PW2 is
	// back to self-consumption.
	forceFloor := max(p.PWReserveWh, x.PWForceFloorWh)
	forced := a.PWForce && !x.GridDown && pw > forceFloor
	if forced {
		dis := max(0, min(net+p.ExportLimitW, p.PWMaxW, (pw-forceFloor)/h*p.PWDischargeEff))
		pw -= dis / p.PWDischargeEff * h
		f.PWDischargeWh = dis * h
		net -= dis
		if net > 0 { // at its floor or its limit: the reserve holds, the grid covers the rest
			f.ImportWh = net * h
			net = 0
		}
	}
	if net > 0 {
		dis := min(net, p.PWMaxW, max(0, (pw-p.PWFloorWh)/h)*p.PWDischargeEff)
		pw -= dis / p.PWDischargeEff * h
		f.PWDischargeWh = dis * h
		if x.GridDown {
			f.UnservedWh = (net - dis) * h
		} else {
			f.ImportWh = (net - dis) * h
		}
	} else {
		surplus := -net
		chg := min(surplus, p.PWMaxW, max(0, (p.PWCapacityWh-pw)/h)/p.PWChargeEff)
		if forced {
			chg = 0
		}
		pw += chg * p.PWChargeEff * h
		f.PWChargeWh = chg * h
		export := surplus - chg
		limit := p.ExportLimitW
		if x.GridDown {
			limit = 0
		}
		// Over the export limit the Multiplus discharges less first (the energy
		// stays in B3), then generation is curtailed.
		if over := export - limit; over > 0 {
			if mp2 < 0 {
				back := min(over, -mp2)
				mp2 += back
				over -= back
				export -= back
			}
			f.CurtailedWh += over * h
			export -= over
		}
		f.ExportWh = export * h
	}

	// DC that still has nowhere to go — B3 full and no way out — is MPPT throttling.
	b3In := dcNet(mp2)
	f.CurtailedWh += max(0, b3In-b3Room) * h

	next := State{
		B3Wh:       s.B3Wh + min(b3In, b3Room)*h,
		PWWh:       pw,
		CarShortWh: s.CarShortWh - car*h,
	}
	f.CarWh = car * h
	f.MinerWh = miner * h
	f.StandbyWh = (p.B3StandbyW + p.PWStandbyW + p.SiteLossW) * h
	f.MP2W = mp2
	return next, f
}

// cableNeeded is the power that must leave the powerhouse for houseW to arrive,
// solving c − (c/V)²R = houseW for the smaller root. Zero when the house needs
// nothing: the cable never carries power back to charge B3.
func (p Params) cableNeeded(houseW float64) float64 {
	if houseW <= 0 {
		return 0
	}
	if p.CableVolts <= 0 || p.CableOhms == 0 {
		return houseW
	}
	k := p.CableOhms / (p.CableVolts * p.CableVolts)
	d := 1 - 4*k*houseW
	if d < 0 {
		return 1 / (2 * k) // past the cable's maximum transfer; can't be met
	}
	return (1 - math.Sqrt(d)) / (2 * k)
}
