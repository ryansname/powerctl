package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"time"

	"github.com/ryansname/powerctl/src/governor"
)

const (
	TopicDynamicAutoState = "homeassistant/switch/powerctl_dynamic_auto/state"

	// TopicCarChargingEnabledState is the state topic for the powerctl_car_charging switch.
	TopicCarChargingEnabledState = "homeassistant/switch/powerctl_car_charging/state"

	// TopicCarChargingBattery3CutoffCmd is the command topic for the Battery 3 SOC cutoff number entity.
	TopicCarChargingBattery3CutoffCmd = "powerctl/number/powerctl_car_charging_b3_cutoff/set"

	// TopicCarChargingBattery3CutoffState is the HA statestream topic for the cutoff entity.
	// HA publishes the optimistic entity state here on connect; powerctl reads from this.
	TopicCarChargingBattery3CutoffState = "homeassistant/number/powerctl_car_charging_b3_cutoff/state"

	dynamicMaxDischargeW = 5000.0
	dynamicMaxChargeW    = 3500.0

	// powerhouseTransferLimitW is the powerhouse cable's rating, shared by both
	// controllers so they cannot drift apart — the baseline one sizes its coarse
	// 255W inverter steps against it, the dynamic one trims the remainder.
	powerhouseTransferLimitW = 4500.0

	// powerhouseNetFailsafeW is the measured cable flow above which discharge sheds.
	// The transfer limit sums the component meters so the Multiplus isn't in its own
	// calculation, but they can't see generation behind a dead meter (an inverter stuck
	// on with its Shelly offline). The margin keeps ordinary meter disagreement near the
	// limit from tripping it; discharge may rise again only below the limit itself.
	powerhouseNetFailsafeW = powerhouseTransferLimitW + 100.0

	// dynamicExportLimit caps total sell-back at the grid meter, the whole-house
	// analogue of the powerhouse cable's transfer limit above. Unlike that one it
	// is not a conductor rating — it bounds what the whole site pushes back to the
	// grid, so the Multiplus stops discharging (and is eventually forced to absorb)
	// once the house as a whole is exporting this much.
	//
	// Starting deliberately above the nominal 5kW: this constraint is new, so the
	// first pass is set to bind only on genuine over-export rather than to trim
	// normal operation. Lower it toward 5000 once its behaviour is confirmed.
	dynamicExportLimit = 5500.0

	// carChargingMinHeadroom requires at least this much transfer-limit headroom to engage.
	carChargingMinHeadroom = 1500.0

	// b3ChargeTargetSOC is the SOC the forecast-aware charge limit aims to reach by the end of
	// the solar day. Deliberately above 100%: SOC never reads above 100, so it acts as pacing
	// margin rather than a stop point. At 98% the battery-side solar the limit counted on didn't
	// arrive and B3 finished around 80%; the extra ~7.4kWh covers that shortfall. When B3 is
	// actually full, CCL/CVL bring charging down.
	b3ChargeTargetSOC = 115.0

	// b3SolarEndThresholdKw is the (pre-multiplier Solcast) generation above which a forecast
	// period still counts as "solar producing" when locating the end of the solar day.
	b3SolarEndThresholdKw = 0.05

	// constraintProximity is how close (as a fraction of its limit) the setpoint must be to a
	// constraint for that constraint to be surfaced in the debug table.
	constraintProximity = 0.25

	// b3DischargeLimitZeroSOC / b3DischargeLimitFullSOC define the Battery 3 SOC window over
	// which max discharge is tapered for low-SOC protection. At/below Zero, MaxDischarge is 0;
	// at/above Full, MaxDischarge is unrestricted. Linear in between, no hysteresis.
	b3DischargeLimitZeroSOC = 10.0
	b3DischargeLimitFullSOC = 20.0

	// B3 10–50% and Powerwall 10–90% are mapped onto 0–1; while B3 is behind, the Multiplus
	// backs off b3BalanceGainW per unit of the gap. See b3BalanceOffset.
	b3BalanceZeroSOC = 10.0
	b3BalanceFullSOC = 50.0
	pwBalanceZeroSOC = 10.0
	pwBalanceFullSOC = 90.0
	b3BalanceGainW   = 2000.0

	// cclOverflowHeadroomA is the target margin below CCL (in amps) that the Multiplus
	// maintains by discharging when solar pushes battery current above CCL - margin.
	cclOverflowHeadroomA = 5.0

	// cvlOverflowRampStartV is the voltage offset below CVL where the discharge floor
	// begins to ramp up from zero.
	cvlOverflowRampStartV = 0.20

	// cvlOverflowTargetOffsetV is the voltage offset below CVL where the ramp reaches
	// fraction=1 (floor matches current solar). Above CVL - targetOffset, fraction
	// exceeds 1.0 so the floor over-corrects, dragging voltage back to exactly this
	// point. Steady state settles at CVL - targetOffset.
	cvlOverflowTargetOffsetV = 0.02

	// cvlVoltageEMATau is the smoothing time constant for the Battery 3 voltage feeding
	// the CVL overflow ramp. An EMA (not a rolling max) is used: the max rode the top of
	// the measurement noise, biasing the ramp high and latching transient spikes. ~8s
	// roughly halves discharge jitter while staying ~2-3s responsive.
	cvlVoltageEMATau = 8 * time.Second

	// cvlIRCompOhms strips the Multiplus's own IR contribution out of the measured terminal
	// voltage before it feeds the CVL ramp: V_adj = V_term - I_mp*R, with I_mp ≈ Multiplus
	// AC power / voltage (charging positive; inverter efficiency folds into R). Without this
	// the ramp reacts to a voltage the Multiplus itself moves — charging lifts V_term over the
	// ramp knee, the floor forces discharge, V_term collapses, the floor releases, and it
	// limit-cycles. V_adj = V_oc + I_solar*R is independent of the setpoint, breaking the loop.
	// ~1.5mΩ from observed ΔV/ΔI (~0.04V per ~27A swing).
	cvlIRCompOhms = 0.0015

	// cvlChargeTaperBandV is the width of the voltage band ending at the discharge ramp start
	// (CVL - cvlOverflowRampStartV) over which MaxCharge is tapered from full to zero. It hands
	// voluntary charging → 0 → discharge over continuously as V_adj rises, so the setpoint no
	// longer steps ~1.5kW when the discharge floor first engages.
	cvlChargeTaperBandV = 0.10

	// dynamicTickSeconds is the setpoint keepalive interval: the last setpoint is
	// republished to the Cerbo this often even when nothing changed. It is not the
	// compute cadence — the setpoint is recalculated on every inbound reading.
	// Declared in seconds and scaled up to a Duration, so a fractional tick stays
	// exact — deriving it the other way round would be integer division on a
	// Duration and would truncate.
	dynamicTickSeconds = 5.0
	dynamicTick        = dynamicTickSeconds * time.Second

	// --- voltage discharge limit ---------------------------------------------
	//
	// Exporting raises grid voltage, and the Multiplus is a strong actuator: a
	// step test measured ~3.3 V/kW, so its full 3kW swings the bus ~10V — enough
	// to trip the rest of the fleet. The limit is a discharge ceiling: it throttles
	// down from the current output while voltage is high, and recovers while voltage
	// is low. Up to voltageCapBaseW the Multiplus has free rein. Above it the ceiling
	// never sits more than voltageAtLimitMarginW over the current output, because how
	// the bus behaves at a power level not recently run is unknown — after a drop
	// from 5kW, demand must not jump straight back there.
	//
	// Thresholds are on the raw Multiplus reading, which sits on a ~1V lattice
	// (…248.6, 249.6, 250.6…). Exact voltage does not matter, only whether to
	// throttle, and the raw reading presents within a couple of seconds.

	// voltageThrottleV: above this the ceiling sheds from the current output.
	voltageThrottleV = 253.0

	// voltageRelaxV: below this the ceiling may rise.
	// Between this and voltageThrottleV the ceiling holds.
	voltageRelaxV = 251.0

	// Ceiling slew rates. Relaxing overshoot ≈ rate × lag × 3.3 V/kW: 50 W/s over
	// ~4s of reading lag is ~0.7V, so a relax that starts below 251 tops out
	// before the throttle threshold.
	voltageShedRateWps  = 50.0
	voltageRelaxRateWps = 50.0

	// voltageAtLimitMarginW is how close the output must be to the ceiling to
	// count as pressed against it, and how far above the output a ceiling over
	// voltageCapBaseW may sit. Covers the Multiplus's setpoint tracking error.
	voltageAtLimitMarginW = 150.0

	// voltageCapBaseW is the default ceiling: voltage permitting, the Multiplus can
	// step anywhere up to it. Above it, up to dynamicMaxDischargeW, the ceiling rises
	// at voltageExtendRateWps only while the output is pressed against it: only long
	// steady loads need that much, so they can afford to earn it slowly.
	voltageCapBaseW      = 3000.0
	voltageExtendRateWps = 2.0 // 120 W/min

	// voltageCapMaxDtSeconds bounds one ceiling step. The controller runs off
	// inbound readings, not a ticker, and the bridge feeding it drops updates when
	// its channel backs up — so a gap can be arbitrarily long. Without a bound, one
	// step after a stall would move the ceiling further than the slew rate allows.
	voltageCapMaxDtSeconds = 5.0

	// mp2PowerLagWindowSeconds covers the reporting lag of site power (a steady 5s)
	// relative to the Multiplus's own sub-second power reading. Site power contains
	// the Multiplus's output, which the export limit strips back out. Pairing a fresh
	// Multiplus reading with a stale total counts every watt it has just added as
	// headroom, so the strip uses the least-discharging power over this window.
	mp2PowerLagWindowSeconds = 15

	// --- frequency discharge limit -------------------------------------------
	// Off-grid, the Powerwall raises frequency to curtail generation it cannot
	// absorb. Modelled on the AS/NZS 4777.2 over-frequency response: when smoothed
	// frequency reaches the start, the actual discharge at that moment is
	// latched as Pref, and while above it MaxDischarge follows a straight line from
	// Pref down to 0 at freqCapEndHz. Starting from real output there is no step
	// and every Hz sheds the same share, whatever the Multiplus was doing; within
	// the band the limit can recover along the line but never past Pref, so load
	// that grows mid-event lands on the Powerwall. While above the start Pref drains
	// toward 0, handing load back to the AC PV the Powerwall curtailed (left alone
	// the two settle partway down their lines, with B3 discharging while PV is
	// thrown away). Below the start the cap holds at Pref for freqReleaseHold
	// before it is released, so the AC PV rebounds first; going back above resumes
	// the same drain rather than re-latching.
	// Off-grid the start is freqCapStartHz: the Powerwall holds ~49.8Hz wanting
	// charge and ~50Hz content, and Primo derates from 50.25Hz, so the Multiplus
	// sheds alongside it. Grid-on the grid sets frequency and shedding achieves
	// nothing, but Inv10's ~0.26Hz steps read a normal 50.1Hz grid as 50.36Hz often
	// enough to latch at 50.25; freqCapStartGridOnHz still catches a real grid event,
	// and a sudden outage latches as soon as the grid is seen off.
	// Shedding the Multiplus only lets the DC-coupled Solar 3/4 charge B3 or
	// throttle, never trips anything.
	freqCapStartHz       = 50.25
	freqCapStartGridOnHz = 51.0
	freqCapEndHz         = 53.5 // 1Hz under the Powerwall's 54.5Hz maximum
	// freqEMATau smooths the Multiplus frequency reading. It is quantised to a
	// ~0.26Hz lattice (cycle-timed: ~9720/n Hz) and dithers between neighbouring
	// points, so a time-weighted average recovers the frequency between them and
	// turns ~1kW curve steps into a continuous limit.
	freqEMATau = 5 * time.Second
	// freqCapRelaxRateWps is how fast the limit may rise; it falls immediately.
	// Slow, as the Primo is slow to come back once it has derated.
	freqCapRelaxRateWps = 10.0
	// Below freqCapFastRelaxHz the Powerwall is short of power, not just content:
	// the hold is skipped and the limit relaxes at freqCapFastRelaxRateWps.
	freqCapFastRelaxHz      = 49.0
	freqCapFastRelaxRateWps = 100.0
	// freqPrefDrainWps is how fast Pref falls while the frequency is above the start.
	freqPrefDrainWps = 10.0
	// freqReleaseHold is how long the frequency must stay below the start to release.
	freqReleaseHold = 60 * time.Second

	priorityCarCharge = "CarCharge"
	priorityCharge    = "Charge"
)

// DynamicInverterConfig holds configuration for the dynamic (Multiplus) inverter controller.
type DynamicInverterConfig struct {
	Input DynamicInputConfig
}

// DynamicInverterState holds runtime state for the dynamic controller.
type DynamicInverterState struct {
	houseLoadMax        governor.RollingMinMax // 1-min max of house load
	houseSideGeneration governor.RollingMinMax // 1-min tracking of solar_1 + inverter_1_9
	cvlVoltageEMA       governor.EMA           // EMA-smoothed IR-compensated Battery 3 voltage (V_adj); CVL ramp input
	mp2PowerMax         governor.RollingMinMax // Multiplus AC power over mp2PowerLagWindowSeconds; Max = least discharging

	// voltageCapW is the current discharge ceiling in W. Persists across ticks —
	// it is the controller's only memory of how much curtailment the bus needs.
	voltageCapW float64
	// voltageCapInit guards the zero value: a fresh state starts at the base ceiling.
	voltageCapInit bool
	// voltageCapAt is when the ceiling last stepped, so the next step can use
	// the real elapsed time.
	voltageCapAt time.Time

	freqEMA governor.EMA // smoothed Multiplus AC-in frequency; frequency limit input
	// freqCapW is the current frequency discharge limit in W. freqCapInit guards
	// the zero value; freqCapAt times the relax slew like voltageCapAt.
	freqCapW    float64
	freqCapInit bool
	freqCapAt   time.Time
	// freqPrefW is the discharge latched as the frequency crossed the start, drained
	// since; freqLatched is whether one is held. freqBelowS is how long the latch
	// has been below the start, toward freqReleaseHold.
	freqPrefW   float64
	freqLatched bool
	freqBelowS  float64
}

// DynamicDebugInfo contains mode states for the dynamic controller debug output.
type DynamicDebugInfo struct {
	Auto               bool
	Priority           string
	Setpoint           float64
	Headroom           float64
	HeadroomActive     bool // true when the transfer-limit headroom is near/binding the setpoint
	Battery3SOC        float64
	CarCharging        string  // "" = disabled, "active", or gate reason (e.g. "gated: soc")
	CCLOverflowW       float64 // watts the CCL-overflow constraint requires as minimum discharge
	CCLChargeMaxW      float64 // max charge W the CCL headroom allows (dynamicMaxChargeW when unrestricted)
	CVLOverflowW       float64 // watts the CVL-overflow constraint requires as minimum discharge
	B3ChargeMaxW       float64 // max charge W from forecast charge limit (dynamicMaxChargeW when unrestricted)
	B3ExpectedFinalKwh float64 // projected EOD B3 energy from current SOC + forecast battery-side solar (no powerhouse charging)
	B3DischargeMaxW    float64 // max discharge W from B3 low-SOC taper (dynamicMaxDischargeW when unrestricted)
	PWOffsetW          float64 // signed discharge W added to intent by the Powerwall + B3 balance offsets
	ExportCapW         float64 // max discharge W the whole-house export limit allows (dynamicMaxDischargeW when unrestricted)
	// BusVoltage is the Multiplus reading driving VoltageCapW, the current
	// discharge ceiling. Unlike the other fields these are reported
	// unconditionally: the ceiling is stateful, so hiding it while it happens not
	// to bind would make it impossible to tell settling from hunting.
	BusVoltage  float64 // V, raw Multiplus AC-in reading (0 = no reading)
	VoltageCapW float64 // W, current discharge ceiling from the voltage limit
	CableNetW   float64 // W, measured cable flow feeding the same ceiling as a failsafe
	GridFreqHz  float64 // Hz, smoothed Multiplus AC-in frequency driving FreqCapW
	FreqCapW    float64 // W, current discharge limit from the frequency curve
	FreqPrefW   float64 // W, discharge latched when the frequency crossed into the band
	FreqLatched bool    // a Pref is held (frequency in the band)
}

// DynamicModeConstraint encodes a mode's desired setpoint and its allowed range.
// Negative setpoint = discharge; positive = charge.
// Constraint-only modes (TransferLimit, FrequencyLimit, CCLOverflow, SOCChargeLimit) leave Target=0.
// Intent modes (Supply, Charge, CarCharging) set Target to their desired value.
// Combine with add(); call Setpoint() to resolve.
//
// Invariant: at most one mode in a chain has a non-zero Target.
// intentConstraint enforces mutual exclusivity before building the chain.
//
// Tie-break when lo > hi: clamp(v, lo, hi) returns lo (the lower bound) when lo > hi.
// In Setpoint(): lo = MinCharge - MaxDischarge, hi = MaxCharge (reduced by MinDischarge).
// When the transfer limit is over capacity it sets MinCharge=500 and MaxDischarge=0,
// making lo=500. If the SOC limit simultaneously caps MaxCharge=0, hi=0 and lo(500) > hi(0) →
// Setpoint returns 500W charge. Transfer-limit forced absorption always wins over MaxCharge caps,
// which is correct: the bus needs to shed that power regardless of B3's SOC.
type DynamicModeConstraint struct {
	Target       float64 // signed desired setpoint; 0 = no preference
	MinCharge    float64 // floor: must charge at least this much (positive; over-limit case)
	MinDischarge float64 // floor: must discharge at least this much (positive magnitude; CCL overflow)
	MaxDischarge float64 // cap: max discharge allowed (positive magnitude)
	MaxCharge    float64 // cap: max charge allowed
}

// add merges two constraints. Ranges intersect (most restrictive). Targets sum.
// Because at most one mode has a non-zero Target, the sum equals that mode's value.
func (a DynamicModeConstraint) add(b DynamicModeConstraint) DynamicModeConstraint {
	return DynamicModeConstraint{
		Target:       a.Target + b.Target,
		MinCharge:    max(a.MinCharge, b.MinCharge),
		MinDischarge: max(a.MinDischarge, b.MinDischarge),
		MaxDischarge: min(a.MaxDischarge, b.MaxDischarge),
		MaxCharge:    min(a.MaxCharge, b.MaxCharge),
	}
}

// Setpoint clamps Target to [MinCharge-MaxDischarge, hi] where hi is MaxCharge reduced
// by MinDischarge when active. See type-level comment for the lo>hi tie-break.
func (c DynamicModeConstraint) Setpoint() float64 {
	lo := c.MinCharge - c.MaxDischarge
	hi := c.MaxCharge
	if c.MinDischarge > 0 {
		hi = min(hi, -c.MinDischarge)
	}
	return clamp(c.Target, lo, hi)
}

func clamp(v, lo, hi float64) float64 { return max(lo, min(hi, v)) }

// transferLimitConstraint returns the range constraint enforcing the 4.5kW transfer limit.
// When over the limit, MaxDischarge=0 and MinCharge>0 (must absorb excess).
// When under the limit, MaxDischarge is capped to available headroom.
//
// busLoadExcludingMP2 = solar_1 + inverters 1-9, the component meters, so MP2's own output
// never enters the calculation. The measured cable flow backs this up as a failsafe — see
// powerhouseNetFailsafeW.
func transferLimitConstraint(busLoadExcludingMP2 float64) DynamicModeConstraint {
	headroom := powerhouseTransferLimitW - busLoadExcludingMP2
	if headroom < 0 {
		return DynamicModeConstraint{
			MinCharge:    min(-headroom, dynamicMaxChargeW),
			MaxDischarge: 0,
			MaxCharge:    dynamicMaxChargeW,
		}
	}
	return DynamicModeConstraint{
		MaxDischarge: min(headroom, dynamicMaxDischargeW),
		MaxCharge:    dynamicMaxChargeW,
	}
}

// exportLimitConstraint returns the range constraint enforcing the whole-house
// sell-back limit. Structurally identical to transferLimitConstraint: when over
// the limit, MaxDischarge=0 and MinCharge>0 (must absorb the excess); when under,
// MaxDischarge is capped to the remaining export headroom.
//
// exportExcludingMP2 = MultiplusACPower - SitePower, i.e. what the house would be
// exporting (positive) if the Multiplus were idle.
//
// The sign juggling matters. SitePower is +ve importing / -ve exporting, so raw
// export is -SitePower. SitePower already contains the Multiplus's own output
// (MultiplusACPower, -ve when inverting), which must be stripped back out or the
// inverter eats its own headroom: every watt it exports would appear as less
// headroom, and it would throttle itself to a standstill well short of the limit.
// Removing its contribution gives -(SitePower - MultiplusACPower), the expression
// above.
//
// Deliberately NOT clamped at zero. When the house is importing, exportExcludingMP2
// goes negative and the headroom correctly exceeds dynamicExportLimit — the
// Multiplus may discharge that much before any of it reaches the grid. This mirrors
// transferLimitConstraint, which likewise takes its bus load signed.
func exportLimitConstraint(exportExcludingMP2 float64) DynamicModeConstraint {
	headroom := dynamicExportLimit - exportExcludingMP2
	if headroom < 0 {
		return DynamicModeConstraint{
			MinCharge:    min(-headroom, dynamicMaxChargeW),
			MaxDischarge: 0,
			MaxCharge:    dynamicMaxChargeW,
		}
	}
	return DynamicModeConstraint{
		MaxDischarge: min(headroom, dynamicMaxDischargeW),
		MaxCharge:    dynamicMaxChargeW,
	}
}

// voltageCapDt returns the seconds elapsed since the ceiling last stepped and
// records now as the new step time. The controller recalculates on every inbound
// reading (~1s, and skippable when the input bridge drops one) rather than on
// dynamicTick, so the interval has to be measured rather than assumed. The first
// step has no predecessor to measure against and so advances by nothing; the
// clamp also absorbs a backwards clock.
func voltageCapDt(state *DynamicInverterState, now time.Time) float64 {
	prev := state.voltageCapAt
	state.voltageCapAt = now
	if prev.IsZero() {
		return 0
	}
	return clamp(now.Sub(prev).Seconds(), 0, voltageCapMaxDtSeconds)
}

// updateVoltageCap steps the discharge ceiling by dt seconds against the
// Multiplus voltage reading v and its actual discharge, and returns the
// resulting constraint.
//
//   - v > throttle threshold: shed from the current output (not from a
//     ceiling that may be well above it).
//   - v < relax threshold: rise at the relax rate up to voltageCapBaseW; above
//     it, only while the output is pressed against the ceiling, and at the
//     slower extension rate.
//   - otherwise: hold.
//
// Measured cable flow over powerhouseNetFailsafeW sheds the same way, and at or above
// the transfer limit it blocks relaxing. Neither needs a voltage reading.
//
// In every case a ceiling above voltageCapBaseW is first bounded to the actual
// output plus the at-limit margin, so room over the base is never kept unused.
// No reading (v=0) holds; relaxing on absent data would quietly disable the
// limit. Charging is never restricted: it pulls voltage down.
func updateVoltageCap(
	state *DynamicInverterState,
	v float64,
	actualDischargeW float64,
	cableNetW float64,
	dt float64,
) DynamicModeConstraint {
	if !state.voltageCapInit {
		state.voltageCapW = voltageCapBaseW
		state.voltageCapInit = true
	}

	atLimit := actualDischargeW >= state.voltageCapW-voltageAtLimitMarginW
	state.voltageCapW = min(state.voltageCapW, max(voltageCapBaseW, actualDischargeW+voltageAtLimitMarginW))

	canRelax := v > 0 && v < voltageRelaxV && cableNetW < powerhouseTransferLimitW
	switch {
	case v > voltageThrottleV || cableNetW > powerhouseNetFailsafeW:
		state.voltageCapW = min(state.voltageCapW, actualDischargeW) - voltageShedRateWps*dt
	case canRelax && state.voltageCapW < voltageCapBaseW:
		// Stop at the base rather than carry a fast step past it.
		state.voltageCapW = min(state.voltageCapW+voltageRelaxRateWps*dt, voltageCapBaseW)
	case canRelax && atLimit:
		state.voltageCapW += voltageExtendRateWps * dt
	}
	state.voltageCapW = clamp(state.voltageCapW, 0, dynamicMaxDischargeW)

	return DynamicModeConstraint{
		MaxDischarge: state.voltageCapW,
		MaxCharge:    dynamicMaxChargeW,
	}
}

// stepVoltageCap advances the voltage ceiling for this input. Distinct from the
// export limit — that one bounds how much power leaves the site, this one bounds
// the voltage rise exporting causes.
func stepVoltageCap(input DynamicInput, state *DynamicInverterState) DynamicModeConstraint {
	return updateVoltageCap(
		state,
		input.MultiplusACInVoltage,
		max(0, -input.MultiplusACPower),
		input.PowerhouseNetPower,
		voltageCapDt(state, time.Now()),
	)
}

// frequencyCapStart is where the frequency limit latches: freqCapStartHz off-grid,
// freqCapStartGridOnHz while the grid is up.
func frequencyCapStart(gridAvailable bool) float64 {
	if gridAvailable {
		return freqCapStartGridOnHz
	}
	return freqCapStartHz
}

// frequencyLineFraction is the share of Pref allowed at a frequency inside the band:
// 1 at startHz, 0 at freqCapEndHz and beyond.
func frequencyLineFraction(hz, startHz float64) float64 {
	return clamp((freqCapEndHz-hz)/(freqCapEndHz-startHz), 0, 1)
}

// smoothFrequency folds a raw Multiplus frequency reading into the EMA. A reading at
// or past freqCapEndHz resets the EMA to it, so the line hits 0 at once and recovers
// from the spike rather than from a smoothed value that lagged below it: a full
// Powerwall gives only a short window up there before it drops the whole house.
func smoothFrequency(state *DynamicInverterState, rawHz float64) float64 {
	state.freqEMA.Update(rawHz)
	if rawHz >= freqCapEndHz {
		state.freqEMA.Reset(rawHz)
	}
	return state.freqEMA.Value()
}

// updateFrequencyCap steps the frequency discharge limit. At or above startHz
// (smoothed) it latches the current actual discharge as Pref on entry, then drains
// Pref and targets it along the line; below it, it holds Pref for freqReleaseHold,
// then releases to dynamicMaxDischargeW. The limit
// moves down at once and up at no more than freqCapRelaxRateWps (below
// freqCapFastRelaxHz it releases at once and relaxes faster), so a reading
// dithering across lattice points settles low instead of bouncing. A fresh state
// starts on its target. Charging is never limited.
func updateFrequencyCap(
	state *DynamicInverterState,
	smoothedHz float64,
	actualDischargeW float64,
	startHz float64,
	dt float64,
) DynamicModeConstraint {
	fastRelax := smoothedHz > 0 && smoothedHz < freqCapFastRelaxHz
	target := dynamicMaxDischargeW
	switch {
	case smoothedHz >= startHz:
		if state.freqLatched {
			state.freqPrefW = max(0, state.freqPrefW-freqPrefDrainWps*dt)
		} else {
			state.freqPrefW = clamp(actualDischargeW, 0, dynamicMaxDischargeW)
			state.freqLatched = true
		}
		state.freqBelowS = 0
		target = state.freqPrefW * frequencyLineFraction(smoothedHz, startHz)
	case state.freqLatched:
		state.freqBelowS += dt
		if fastRelax || state.freqBelowS >= freqReleaseHold.Seconds() {
			state.freqLatched = false
		} else {
			target = state.freqPrefW
		}
	}
	if !state.freqCapInit {
		state.freqCapW = target
		state.freqCapInit = true
	}
	relaxRate := freqCapRelaxRateWps
	if fastRelax {
		relaxRate = freqCapFastRelaxRateWps
	}
	state.freqCapW = min(target, state.freqCapW+relaxRate*dt)
	return DynamicModeConstraint{MaxDischarge: state.freqCapW, MaxCharge: dynamicMaxChargeW}
}

// frequencyCapDt is voltageCapDt for the frequency limit's own step clock.
func frequencyCapDt(state *DynamicInverterState, now time.Time) float64 {
	prev := state.freqCapAt
	state.freqCapAt = now
	if prev.IsZero() {
		return 0
	}
	return clamp(now.Sub(prev).Seconds(), 0, voltageCapMaxDtSeconds)
}

// cvlCompensatedVoltage strips the Multiplus's own IR contribution out of the measured terminal
// voltage so the CVL ramp reacts to battery state rather than to its own setpoint:
//
//	V_adj = V_term - I_mp*R,  I_mp ≈ multiplusACPower / V_term  (charging positive)
//
// V_adj = V_oc + I_solar*R is independent of the setpoint, which is what breaks the CVL
// charge/discharge limit cycle. See cvlIRCompOhms. No-op at 0V.
func cvlCompensatedVoltage(vTerm, multiplusACPower float64) float64 {
	if vTerm <= 0 {
		return vTerm
	}
	impA := multiplusACPower / vTerm
	return vTerm - impA*cvlIRCompOhms
}

// cvlOverflowConstraint shapes charging and discharging around the CVL as a single continuous
// curve in the (IR-compensated, smoothed) voltage:
//   - Below the discharge ramp start (CVL - rampStartV), MaxCharge tapers from full to 0 over
//     cvlChargeTaperBandV, so voluntary charging winds down before the discharge floor engages.
//   - From (CVL - rampStartV) the MinDischarge floor is (fraction * solar34W): fraction ramps
//     0→1 up to (CVL - targetOffsetV), then past 1 toward CVL. The over-correction drags voltage
//     back down; equilibrium settles at exactly (CVL - targetOffsetV).
//
// The taper→floor handoff is continuous (charge → 0 → discharge, no step). Returns no-op when
// CVL is unknown.
func cvlOverflowConstraint(voltage, cvl, solar34W float64) DynamicModeConstraint {
	base := DynamicModeConstraint{
		MaxDischarge: dynamicMaxDischargeW,
		MaxCharge:    dynamicMaxChargeW,
	}
	if cvl <= 0 {
		return base
	}
	rampStart := cvl - cvlOverflowRampStartV

	// Taper MaxCharge to zero over the band ending at rampStart for a smooth charge→discharge
	// handoff. Full charge below the band; zero at/above rampStart (the discharge regime).
	chargeFrac := clamp((rampStart-voltage)/cvlChargeTaperBandV, 0, 1)
	base.MaxCharge = chargeFrac * dynamicMaxChargeW

	rampWidth := cvlOverflowRampStartV - cvlOverflowTargetOffsetV
	fraction := max(0, (voltage-rampStart)/rampWidth)
	base.MinDischarge = min(fraction*solar34W, dynamicMaxDischargeW)
	return base
}

// cclOverflowConstraint keeps total battery current cclOverflowHeadroomA amps below the BMS CCL,
// in both directions. headroomA is the amps of charge current still available beyond battery-side
// solar before reaching CCL - headroom; converted to watts (× voltage) the same way for charge and
// discharge:
//   - headroomA > 0: cap MaxCharge at headroomA × voltage so solar + Multiplus charge stays under
//     the limit (the Multiplus may still charge the remaining headroom).
//   - headroomA < 0: solar alone already exceeds the limit, so force MinDischarge of the excess
//     (−headroomA × voltage) to relieve MPPT throttling.
//
// Returns no constraint when voltage is unavailable (0V at startup).
func cclOverflowConstraint(solar3A, solar4A, ccl, voltage float64) DynamicModeConstraint {
	if voltage <= 0 {
		return DynamicModeConstraint{MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW}
	}
	headroomA := (ccl - cclOverflowHeadroomA) - (solar3A + solar4A)
	headroomW := headroomA * voltage
	return DynamicModeConstraint{
		MinDischarge: min(max(0, -headroomW), dynamicMaxDischargeW),
		MaxDischarge: dynamicMaxDischargeW,
		MaxCharge:    min(max(0, headroomW), dynamicMaxChargeW),
	}
}

// b3ForecastChargeLimit caps voluntary Multiplus charging so Battery 3 reaches b3ChargeTargetSOC
// by the end of the forecast solar day, accounting for the battery-side solar (Solar 3 & 4) still
// expected to arrive. The remaining-solar forecast is used as published: it already declines
// monotonically as the day is consumed, so carrying a running minimum over it added no pessimism
// and only risked latching an overnight zero for the whole day. The energy gap to target minus
// that expected solar is the deficit the powerhouse side must supply; spreading it over the
// hours until solar end gives the rate cap.
// MaxCharge is 0 once battery-side solar alone covers the gap (or B3 is already at target), and
// full once solar has ended (the surplus-only charge intent gates actual charging anyway).
// Transfer-limit forced absorption is unaffected — MinCharge beats MaxCharge via the lo>hi
// tie-break (see DynamicModeConstraint comment).
func b3ForecastChargeLimit(
	soc float64,
	capacityWh float64,
	forecastRemainingWh float64,
	solarMultiplier float64,
	forecast governor.ForecastPeriods,
	now time.Time,
) DynamicModeConstraint {
	c := DynamicModeConstraint{
		MaxDischarge: dynamicMaxDischargeW,
		MaxCharge:    dynamicMaxChargeW,
	}

	gapWh := max(0, (b3ChargeTargetSOC-soc)/100*capacityWh)
	if gapWh == 0 {
		c.MaxCharge = 0 // already at/above target: no voluntary charge
		return c
	}

	deficitWh := gapWh - solarMultiplier*forecastRemainingWh
	if deficitWh <= 0 {
		c.MaxCharge = 0 // battery-side solar alone reaches target
		return c
	}

	hours := forecast.FindSolarEndTime(b3SolarEndThresholdKw).Sub(now).Hours()
	if hours <= 0 {
		return c // solar ended (or no forecast): allow full charge to close the gap
	}

	c.MaxCharge = clamp(deficitWh/hours, 0, dynamicMaxChargeW)
	return c
}

// b3SOCDischargeLimit caps MaxDischarge linearly from 0W at b3DischargeLimitZeroSOC up to
// dynamicMaxDischargeW at b3DischargeLimitFullSOC, protecting Battery 3 from over-discharge
// at low SOC. Held flat (0 below Zero, unrestricted above Full). No hysteresis.
func b3SOCDischargeLimit(soc float64) DynamicModeConstraint {
	fraction := clamp((soc-b3DischargeLimitZeroSOC)/(b3DischargeLimitFullSOC-b3DischargeLimitZeroSOC), 0, 1)
	return DynamicModeConstraint{
		MaxDischarge: dynamicMaxDischargeW * fraction,
		MaxCharge:    dynamicMaxChargeW,
	}
}

// pwOffsetCurve maps Powerwall SOC (%, ascending) to the extra Multiplus discharge (W)
// that balances the two batteries. It is open-loop on SOC, which moves far too slowly
// (~1%/h per 100W) for the balance to oscillate; the Powerwall settles wherever the
// offset matches its own draw, so cable losses are absorbed without being modelled.
//   - 100%→95%: negative — back the Multiplus off so the Powerwall drains, keeping room
//     to absorb generation when the grid drops.
//   - 95%→20%: small positive — cover losses, preferring to drain the big battery.
//   - 20%→5%: steep — emergency recharge of the Powerwall.
var pwOffsetCurve = []struct{ SOC, OffsetW float64 }{
	{5, 5000},
	{20, 500},
	{40, 250},
	{95, 0},
	{100, -1000},
}

// powerwallOffset returns the signed discharge offset (W, positive = more Multiplus
// discharge) for powerwallSOC, linearly interpolated along pwOffsetCurve and held flat
// beyond its ends. No hysteresis. Zero when the SOC is unavailable: a dead bridge holds
// its last reading, and acting on a frozen 5% would pin the Multiplus at full output.
func powerwallOffset(powerwallSOC float64, available bool) float64 {
	if !available {
		return 0
	}
	c := pwOffsetCurve
	if powerwallSOC <= c[0].SOC {
		return c[0].OffsetW
	}
	for i := 1; i < len(c); i++ {
		if powerwallSOC <= c[i].SOC {
			f := (powerwallSOC - c[i-1].SOC) / (c[i].SOC - c[i-1].SOC)
			return c[i-1].OffsetW + f*(c[i].OffsetW-c[i-1].OffsetW)
		}
	}
	return c[len(c)-1].OffsetW
}

// b3BalanceOffset backs the Multiplus off (W, ≤0) while B3 is further through its
// b3BalanceZeroSOC→b3BalanceFullSOC window than the Powerwall is through
// pwBalanceZeroSOC→pwBalanceFullSOC, so the two drain together rather than B3 emptying
// first. One-sided: it never drives B3 harder, and the caller stops it at zero discharge.
// Zero when the Powerwall SOC is unavailable.
func b3BalanceOffset(b3SOC, powerwallSOC float64, available bool) float64 {
	if !available {
		return 0
	}
	b3Frac := clamp((b3SOC-b3BalanceZeroSOC)/(b3BalanceFullSOC-b3BalanceZeroSOC), 0, 1)
	pwFrac := clamp((powerwallSOC-pwBalanceZeroSOC)/(pwBalanceFullSOC-pwBalanceZeroSOC), 0, 1)
	return -b3BalanceGainW * max(0, pwFrac-b3Frac)
}

// carChargingSetpoint returns the desired Multiplus setpoint for car-charging mode
// (negative = discharge) along with a short status string. Returns 0 setpoint if any
// gate fails. Does not evaluate safety/tariff — those are handled downstream.
// busLoad is the powerhouse bus load excluding the Multiplus (see calculateDynamicSetpoint).
func carChargingSetpoint(input DynamicInput, busLoad float64) (float64, string) {
	if input.CarBattery3Cutoff > 0 && input.Battery3SOC < input.CarBattery3Cutoff {
		return 0, "gated: b3 soc"
	}
	solarProducing := (input.Solar1Power + input.Solar2Power) > 200
	if !solarProducing && (input.CarBattery3Cutoff <= 0 || input.Battery3SOC < input.CarBattery3Cutoff) {
		return 0, "gated: no production"
	}
	headroom := powerhouseTransferLimitW - busLoad
	if headroom < carChargingMinHeadroom {
		return 0, "gated: headroom"
	}
	return -dynamicMaxDischargeW, "active"
}

// intentConstraint determines the winning control intent and returns it as a DynamicModeConstraint.
// Car charging overrides supply/charge when eligible. Peak tariff suppresses charge intent.
// Returns the constraint, the priority label, and the car-charging status string.
func intentConstraint(
	input DynamicInput,
	state *DynamicInverterState,
	busLoad float64,
) (DynamicModeConstraint, string, string) {
	target := state.houseLoadMax.Max() - (input.Solar1Power + input.Solar2Power + input.Inverter1to9Power)

	var c DynamicModeConstraint
	var priority string
	switch {
	case target > 0:
		// Priority 2: Supply — discharge to fill gap
		c = DynamicModeConstraint{Target: -target, MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW}
		priority = "Supply"
	case input.Tariff == TariffPeak:
		// On-peak: suppress charge intent; Target stays 0 (no discharge forced either)
		c = DynamicModeConstraint{MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW}
		if input.Rebate {
			priority = "Peak+"
		} else {
			priority = "Peak"
		}
	default:
		// Priority 3: Charge from Surplus — absorb only the surplus, not all generation
		c = DynamicModeConstraint{Target: min(-target, dynamicMaxChargeW), MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW}
		priority = priorityCharge
	}

	// Car charging overrides the default intent when eligible
	carStatus := ""
	if input.CarChargingEnabled {
		_, reason := carChargingSetpoint(input, busLoad)
		carStatus = reason
		if reason == "active" {
			c = DynamicModeConstraint{Target: -dynamicMaxDischargeW, MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW}
			priority = priorityCarCharge
		}
	}
	return c, priority, carStatus
}

// strategyIntent is what a strategy asks of the Multiplus before the safeties:
// the constraint (one non-zero Target, plus any caps the strategy itself sets)
// and what to report about it.
type strategyIntent struct {
	c          DynamicModeConstraint
	priority   string
	carStatus  string
	pwOffsetW  float64 // signed discharge W the PW2 + B3 balance offsets added
	chargeCapW float64 // the strategy's own charge cap, dynamicMaxChargeW when none
}

// legacyIntent is the rule-based strategy: supply the gap or charge from surplus
// (not on-peak), the car-charging override, the PW2 and B3 balance offsets, and
// the forecast charge limit.
func legacyIntent(
	input DynamicInput,
	state *DynamicInverterState,
	busLoad float64,
	now time.Time,
) strategyIntent {
	intent, priority, carStatus := intentConstraint(input, state, busLoad)

	// Powerwall balance offset: plain addition in both directions, so the setpoint stays
	// continuous across the supply/charge boundary. The range constraints still bound
	// it — notably phChargeLimit, so a negative offset can never charge B3 from the house side.
	pwOffset := powerwallOffset(input.PowerwallSOC, input.PowerwallSOCAvailable)
	intent.Target -= pwOffset
	// B3 balance only trims discharge: taken past 0 it would charge B3 from the B2
	// inverters while the Powerwall carried the house.
	if intent.Target < 0 {
		balanced := min(0, intent.Target-b3BalanceOffset(input.Battery3SOC, input.PowerwallSOC, input.PowerwallSOCAvailable))
		pwOffset += intent.Target - balanced
		intent.Target = balanced
	}

	// Caps MaxCharge to whatever powerhouse charging B3 needs to reach target by
	// solar end given the forecast.
	socLimit := b3ForecastChargeLimit(
		input.Battery3SOC,
		input.Battery3CapacityWh,
		input.ForecastRemainingWh,
		input.SolarMultiplier,
		input.DetailedForecast,
		now,
	)
	return strategyIntent{
		c:          intent.add(socLimit),
		priority:   priority,
		carStatus:  carStatus,
		pwOffsetW:  pwOffset,
		chargeCapW: socLimit.MaxCharge,
	}
}

// calculateDynamicSetpoint computes the desired Multiplus setpoint from a DynamicInput.
// volt is the voltage ceiling from stepVoltageCap, taken as an argument so the other
// constraints can be exercised without it. Returns the clamped setpoint and debug
// info. Updates state as a side effect.
func calculateDynamicSetpoint(
	input DynamicInput,
	state *DynamicInverterState,
	volt DynamicModeConstraint,
) (float64, DynamicDebugInfo) {
	state.houseLoadMax.Update(input.HouseLoad)
	state.houseSideGeneration.Update(input.Solar1Power + input.Inverter1to9Power)
	state.cvlVoltageEMA.Update(cvlCompensatedVoltage(input.Battery3Voltage, input.MultiplusACPower))

	// Strip the Multiplus back out of the slower site meter using its least-discharging
	// power over that meter's lag window. See mp2PowerLagWindowSeconds.
	state.mp2PowerMax.Update(input.MultiplusACPower)
	mp2Settled := state.mp2PowerMax.Max()
	busLoad := input.Solar1Power + input.Inverter1to9Power
	headroom := powerhouseTransferLimitW - busLoad

	// Frequency limit: discharge tapers off as the Powerwall raises frequency.
	// Charging is still allowed so excess generation is absorbed rather than wasted.
	gridFreq := smoothFrequency(state, input.MultiplusACInFrequency)
	freq := updateFrequencyCap(
		state,
		gridFreq,
		max(0, -input.MultiplusACPower),
		frequencyCapStart(input.GridAvailable),
		frequencyCapDt(state, time.Now()),
	)

	now := time.Now()
	strategy := legacyIntent(input, state, busLoad, now)
	if plan, ok := input.Plan.fresh(now); ok && input.PlannerActive {
		strategy = planIntent(plan, input, state)
	} else if input.PlannerActive {
		strategy.priority = "Plan stale: " + strategy.priority
	}

	tl := transferLimitConstraint(busLoad)
	// Whole-house sell-back cap, independent of the powerhouse cable limit above:
	// the cable can be well within rating while the site as a whole over-exports.
	exp := exportLimitConstraint(mp2Settled - input.SitePower)
	cclOF := cclOverflowConstraint(input.Solar3BatteryCurrent, input.Solar4BatteryCurrent, input.Battery3CCL, input.Battery3Voltage)
	cvlOF := cvlOverflowConstraint(state.cvlVoltageEMA.Value(), input.Battery3CVL, input.Solar34Power)
	dischargeLimit := b3SOCDischargeLimit(input.Battery3SOC)

	// Compose: the strategy (single non-zero Target, plus any strategy caps) → the
	// safeties, hard range constraints (Target=0) that bind whichever strategy runs.
	// freq and tl narrow the allowed range; cclOF/cvlOF enforce a minimum discharge floor
	// (transfer-limit MinCharge still wins via lo>hi).
	// phChargeLimit prevents charging from drawing power through the cable from the house side.
	phChargeLimit := DynamicModeConstraint{
		MaxDischarge: dynamicMaxDischargeW,
		MaxCharge:    max(0, input.Solar1Power+input.Inverter1to9Power),
	}
	setpoint := strategy.c.add(freq).add(tl).add(exp).add(volt).add(cclOF).add(cvlOF).add(dischargeLimit).add(phChargeLimit).Setpoint()

	// Surface a constraint in the debug output only when the setpoint is within
	// constraintProximity of its limit — i.e. it is binding or close to binding. Constraints
	// further away are reported at their inactive sentinel so the table hides them.
	nearCap := func(capW float64) bool { // MaxCharge ceiling (positive)
		return capW < dynamicMaxChargeW && math.Abs(setpoint-capW) <= constraintProximity*capW
	}
	nearDischargeCap := func(maxDisW float64) bool { // MaxDischarge floor (negative side)
		return maxDisW < dynamicMaxDischargeW && math.Abs(setpoint+maxDisW) <= constraintProximity*maxDisW
	}
	nearFloor := func(minDisW float64) bool { // MinDischarge forced discharge
		return minDisW > 0 && math.Abs(setpoint+minDisW) <= constraintProximity*minDisW
	}

	cclOverflowW := 0.0
	if nearFloor(cclOF.MinDischarge) {
		cclOverflowW = cclOF.MinDischarge
	}
	cvlOverflowW := 0.0
	if nearFloor(cvlOF.MinDischarge) {
		cvlOverflowW = cvlOF.MinDischarge
	}
	cclChargeMaxW := dynamicMaxChargeW
	if nearCap(cclOF.MaxCharge) {
		cclChargeMaxW = cclOF.MaxCharge
	}
	b3ChargeMaxW := dynamicMaxChargeW
	if nearCap(strategy.chargeCapW) {
		b3ChargeMaxW = strategy.chargeCapW
	}
	b3DischargeMaxW := dynamicMaxDischargeW
	if nearDischargeCap(dischargeLimit.MaxDischarge) {
		b3DischargeMaxW = dischargeLimit.MaxDischarge
	}
	// Export limit: same near-or-binding treatment as the other caps. Its forced
	// absorption (MinCharge, when the site is already over-exporting) surfaces via
	// the same rule the transfer limit uses.
	exportCapW := dynamicMaxDischargeW
	if nearDischargeCap(exp.MaxDischarge) || exp.MinCharge > 0 {
		exportCapW = exp.MaxDischarge
	}
	// Transfer-limit headroom counts as a constraint too: show it when discharge is near the
	// headroom cap, or when over the limit (forcing charge).
	headroomActive := nearDischargeCap(tl.MaxDischarge) || tl.MinCharge > 0

	return setpoint, DynamicDebugInfo{
		Priority:        strategy.priority,
		Setpoint:        setpoint,
		Headroom:        headroom,
		HeadroomActive:  headroomActive,
		Battery3SOC:     input.Battery3SOC,
		CarCharging:     strategy.carStatus,
		CCLOverflowW:    cclOverflowW,
		CCLChargeMaxW:   cclChargeMaxW,
		CVLOverflowW:    cvlOverflowW,
		B3ChargeMaxW:    b3ChargeMaxW,
		B3DischargeMaxW: b3DischargeMaxW,
		PWOffsetW:       strategy.pwOffsetW,
		ExportCapW:      exportCapW,
		BusVoltage:      input.MultiplusACInVoltage,
		VoltageCapW:     volt.MaxDischarge,
		CableNetW:       input.PowerhouseNetPower,
		GridFreqHz:      gridFreq,
		FreqCapW:        freq.MaxDischarge,
		FreqPrefW:       state.freqPrefW,
		FreqLatched:     state.freqLatched,
		// Projected EOD energy if only battery-side solar charges B3 (no powerhouse charging):
		// current stored energy + forecast solar, in kWh.
		B3ExpectedFinalKwh: (input.Battery3SOC/100*input.Battery3CapacityWh + input.SolarMultiplier*input.ForecastRemainingWh) / 1000,
	}
}

// dynamicInverterControl actively manages the Multiplus II setpoint.
// In auto mode it calculates the setpoint; in manual mode it passes through the HA value.
// Always publishes to Cerbo every 5 seconds (no zero-setpoint exception).
func dynamicInverterControl(
	ctx context.Context,
	inputChan <-chan DynamicInput,
	planChan <-chan plannerAction,
	sender *MQTTSender,
	debugChan chan<- DynamicDebugInfo,
) {
	log.Println("Dynamic inverter control started")

	state := &DynamicInverterState{
		houseLoadMax:        governor.NewRollingMinMaxSeconds(60),
		houseSideGeneration: governor.NewRollingMinMaxSeconds(60),
		cvlVoltageEMA:       governor.NewEMA(cvlVoltageEMATau),
		freqEMA:             governor.NewEMA(freqEMATau),
		mp2PowerMax:         governor.NewRollingMinMaxSeconds(mp2PowerLagWindowSeconds),
	}

	var lastSetpoint float64
	var plan plannerAction // the planner's latest action; zero (stale) until one arrives
	var prevCarChargingActive bool
	var carChargingActiveSeen bool
	var prevCarChargingEnabled bool

	ticker := time.NewTicker(dynamicTick)
	defer ticker.Stop()

	send := func(setpoint float64) {
		payload, _ := json.Marshal(map[string]float64{haServiceValueKey: setpoint})
		sender.Send(MQTTMessage{Topic: TopicMultiplusSetpointWrite, Payload: payload, QoS: 0})
	}

	disableCarCharging := func(reason string) {
		log.Printf("Car charging auto-disable: %s\n", reason)
		// retain=false: durability of control state lives in the TOML state file +
		// re-announce, not in a retained MQTT message (see state_store.go).
		sender.Send(MQTTMessage{
			Topic:   TopicCarChargingEnabledState,
			Payload: []byte("OFF"),
			QoS:     1,
			Retain:  false,
		})
	}

	for {
		select {
		case p := <-planChan:
			plan = p

		case input := <-inputChan:
			input.Plan = plan
			autoSetpoint, debug := calculateDynamicSetpoint(input, state, stepVoltageCap(input, state))
			debug.Auto = input.DynamicAutoEnabled

			// Car charging auto-disable state machine (setpoint logic is inside calculateDynamicSetpoint).
			if input.DynamicAutoEnabled && input.CarChargingEnabled {
				switch {
				case input.CarBattery3Cutoff > 0 && input.Battery3SOC < input.CarBattery3Cutoff:
					disableCarCharging(fmt.Sprintf("Battery 3 SOC %.1f%% below cutoff %.1f%%", input.Battery3SOC, input.CarBattery3Cutoff))
				case carChargingActiveSeen && prevCarChargingActive && !input.CarChargingActive:
					disableCarCharging("car charger stopped charging")
				}
			}

			// Press force-data-update on the car when charging is first enabled.
			if input.CarChargingEnabled && !prevCarChargingEnabled {
				sender.CallService("button", "press", "button.plb942_force_data_update", nil)
			}

			// Track edges (independent of toggle state).
			prevCarChargingActive = input.CarChargingActive
			prevCarChargingEnabled = input.CarChargingEnabled
			carChargingActiveSeen = true

			if input.DynamicAutoEnabled {
				if autoSetpoint != lastSetpoint {
					send(autoSetpoint)
				}
				lastSetpoint = autoSetpoint
			} else {
				lastSetpoint = input.MultiplusSetpointCmd
				debug.Priority = "Manual"
				debug.Setpoint = lastSetpoint
			}

			if debugChan != nil {
				select {
				case debugChan <- debug:
				default:
				}
			}

		case <-ticker.C:
			send(lastSetpoint)

		case <-ctx.Done():
			log.Println("Dynamic inverter control stopped")
			return
		}
	}
}
