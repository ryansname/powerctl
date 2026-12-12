package planner

import "time"

// B2Params describe Battery 2 and its inverters for B2Trajectory.
type B2Params struct {
	SlotHours float64

	// CapacityWh is the effective capacity, not the 9.5kWh nameplate: a bad cell
	// has taken roughly half of it.
	CapacityWh float64
	FloorWh    float64
	Eff        float64 // AC out per DC watt drawn

	MaxW       float64 // all inverters, AC
	BaselineW  float64 // the overnight pair, AC
	CableLimit float64 // shared with Solar 1; B2 takes it before the Multiplus

	// Night is [NightStartHour, NightEndHour) local, wrapping midnight.
	NightStartHour int
	NightEndHour   int
}

// DefaultB2Params returns Battery 2 as configured today, with an effective
// capacity to be confirmed.
func DefaultB2Params(slotHours, capacityWh float64) B2Params {
	return B2Params{
		SlotHours:      slotHours,
		CapacityWh:     capacityWh,
		FloorWh:        0.15 * capacityWh,
		Eff:            0.90,
		MaxW:           9 * 255,
		BaselineW:      2 * 255,
		CableLimit:     4500,
		NightStartHour: 17,
		NightEndHour:   5,
	}
}

// B2Slot is one slot of B2Trajectory's input.
type B2Slot struct {
	Start   time.Time
	Solar5W float64 // DC into B2
	Solar1W float64 // shares the cable with B2's inverters
}

// b2SolarThresholdW is the Solar 5 power below which a daytime slot no longer
// counts towards the solar still to come.
const b2SolarThresholdW = 50.0

// B2Trajectory runs Battery 2's rules forward over the horizon and returns its
// AC output per slot and its stored energy at the start of each slot. B2 doesn't
// depend on anything the planner decides, so this is computed once per replan
// and fed to Step as an input.
//
// Per slot the output is the largest of:
//   - full: invert all of Solar 5 (overflow)
//   - night: the baseline pair
//   - day: pace the forecast excess so B2 is full at solar end
//
// capped by the inverters, the cable room Solar 1 leaves, and B2's floor.
func B2Trajectory(p B2Params, b2Wh float64, slots []B2Slot) (outW, storedWh []float64) {
	h := p.SlotHours
	outW = make([]float64, len(slots))
	storedWh = make([]float64, len(slots))
	for i, x := range slots {
		storedWh[i] = b2Wh

		hour := x.Start.Local().Hour()
		night := hour >= p.NightStartHour || hour < p.NightEndHour

		dc := 0.0
		if b2Wh >= p.CapacityWh {
			dc = x.Solar5W
		}
		if night {
			dc = max(dc, p.BaselineW/p.Eff)
		} else if remainWh, hours := solarRemaining(slots[i:], h); hours > 0 {
			dc = max(dc, (b2Wh+remainWh-p.CapacityWh)/hours)
		}

		ac := min(dc*p.Eff, p.MaxW, max(0, p.CableLimit-x.Solar1W))
		ac = min(ac, max(0, (b2Wh-p.FloorWh)/h)*p.Eff)
		ac = max(0, ac)

		outW[i] = ac
		b2Wh = min(p.CapacityWh, b2Wh+(x.Solar5W-ac/p.Eff)*h)
	}
	return outW, storedWh
}

// solarRemaining sums Solar 5 from the first slot until today's solar ends: the
// first slot after noon that falls below the threshold.
func solarRemaining(slots []B2Slot, h float64) (wh, hours float64) {
	for _, x := range slots {
		if x.Solar5W < b2SolarThresholdW && x.Start.Local().Hour() >= 12 {
			break
		}
		wh += x.Solar5W * h
		hours += h
	}
	return wh, hours
}
