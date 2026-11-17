package main

import (
	"context"
	"log"

	"github.com/ryansname/powerctl/src/governor"
)

// b3AbsorbingCCLAmps is the Battery 3 charge current limit below which the BMS is
// judged to be tapering rather than accepting charge freely. Above it the
// Multiplus has somewhere to put powerhouse solar and the transfer limit is not
// needed; below it the cable has to carry the surplus and the limit applies.
const b3AbsorbingCCLAmps = 100.0

// The baseline mode runs a fixed pair of inverters from Battery 2, latched. It engages
// when Battery 2 reaches Float (so the pair is already on as overflow winds down, sparing
// each inverter an extra warmup) or in the evening window. It releases in the day window
// once Battery 2 is genuinely charging again: Solar 5 in Bulk above the threshold.
// Otherwise it holds, so a cloudy morning can't re-engage it. Hours are local.
const (
	baselineEngageHour    = 17 // engage window 17:00-05:00
	baselineReleaseHour   = 5  // release window 05:00-17:00
	baselineReleaseSolarW = 500.0
	baselineInverterPair  = 2
)

// BaselineInverterConfig holds configuration for the baseline inverter controller.
type BaselineInverterConfig struct {
	Input    BaselineInputConfig
	Battery2 BatteryInverterGroup

	WattsPerInverter float64
	MaxTransferPower float64

	OverflowSOCTurnOffStart float64
	OverflowSOCTurnOffEnd   float64
	OverflowSOCTurnOnStart  float64
	OverflowSOCTurnOnEnd    float64
	LowVoltageTurnOnStart   float64
	LowVoltageTurnOnEnd     float64
	LowVoltageTurnOffStart  float64
	LowVoltageTurnOffEnd    float64
}

// BaselineInverterState holds runtime state for the baseline inverter controller.
type BaselineInverterState struct {
	overflow2      BatteryOverflowState
	forecastExcess governor.ForecastExcessState

	gridOffSolarMax    governor.RollingMinMax
	battery2VoltageMin governor.RollingMinMax
	baselineEngaged    bool // overnight latch; starts released, so a restart follows the same rules

	socLimit2      *governor.SteppedHysteresis
	powerCutAllow2 *governor.SteppedHysteresis
	lowVoltage2    *governor.SteppedHysteresis
}

// BaselineDebugInfo contains mode states for the baseline controller debug output.
type BaselineDebugInfo struct {
	Modes         []ModeState
	SafetyReason  string
	ACFreqCurrent float64
	ACFreqP100    float64
	PowerwallSOC  float64

	Battery2LowVoltage    bool
	Battery2VoltageMin    float64
	Battery2VoltageMaxInv int
}

// calculateBaseline advances the baseline latch and returns its power request: the
// inverter pair while engaged, nothing otherwise. Updates state as a side effect.
func calculateBaseline(input BaselineInput, wattsPerInverter float64, state *BaselineInverterState) PowerRequest {
	h := input.Now.Local().Hour()
	engageWindow := h >= baselineEngageHour || h < baselineReleaseHour
	switch {
	case engageWindow || input.Battery2ChargeState == floatChargingState:
		state.baselineEngaged = true
	case !engageWindow && input.Battery2ChargeState == bulkChargingState && input.Battery2SolarPower > baselineReleaseSolarW:
		state.baselineEngaged = false
	}

	watts := 0.0
	if state.baselineEngaged {
		watts = baselineInverterPair * wattsPerInverter
	}
	return PowerRequest{Name: modeBaseline, Watts: watts}
}

// selectBaselineMode computes the desired inverter count and debug info from a BaselineInput.
func selectBaselineMode(
	input BaselineInput,
	config BaselineInverterConfig,
	state *BaselineInverterState,
) (int, BaselineDebugInfo) {
	if input.ACFreqP100_5Min > 52.75 {
		return 0, BaselineDebugInfo{
			SafetyReason:  "High frequency",
			ACFreqCurrent: input.ACFrequency,
			ACFreqP100:    input.ACFreqP100_5Min,
			PowerwallSOC:  input.PowerwallSOC,
		}
	}

	if !input.GridAvailable && input.PowerwallSOC > 90.0 {
		return 0, BaselineDebugInfo{
			SafetyReason:  "Grid off + high Powerwall",
			ACFreqCurrent: input.ACFrequency,
			ACFreqP100:    input.ACFreqP100_5Min,
			PowerwallSOC:  input.PowerwallSOC,
		}
	}

	overflow2 := checkBatteryOverflow(
		input.Battery2ChargeState,
		input.Battery2SOC,
		config.WattsPerInverter,
		&state.overflow2,
	)
	forecastExcess2 := forecastExcessRequest(
		input.ForecastRemainingWh,
		input.DetailedForecast,
		input.Battery2EnergyWh,
		config.WattsPerInverter,
		config.Battery2,
		&state.forecastExcess,
	)

	// Grid off: disable per-battery modes when solar is consistently high (≥3kW over 1h)
	if !input.GridAvailable {
		state.gridOffSolarMax.Update(input.Solar1Power + input.Solar2Power)
		if state.gridOffSolarMax.Max() >= 3000 {
			overflow2.Watts = 0
			forecastExcess2.Watts = 0
		}
	}

	perBattery := maxPowerRequest(overflow2, forecastExcess2)
	baseline := calculateBaseline(input, config.WattsPerInverter, state)

	selected := maxPowerRequest(perBattery, baseline)
	selectedCount := calculateInverterCount(selected.Watts, config.WattsPerInverter)

	// SOC-based limit
	maxB2 := maxInvertersForSOC(input.Battery2SOC, state.socLimit2)
	selectedCount = min(selectedCount, maxB2)

	// Powerhouse transfer limit — skipped while Battery 3 will still take charge,
	// so the Multiplus can absorb the powerhouse solar instead of the cable having
	// to carry it. The BMS charge current limit says that directly; SOC was only
	// ever a proxy for it, and a poor one, since the taper point moves with cell
	// balance and temperature. A missing reading parses as 0, which limits — the
	// safe direction for a cable rating.
	if input.Battery3CCL < b3AbsorbingCCLAmps {
		limit := powerhouseTransferLimit(input.Solar1P90_15Min, config.MaxTransferPower)
		limitCount := int(limit.Watts / config.WattsPerInverter)
		if limitCount < 0 {
			limitCount = 0
		}
		selectedCount = min(selectedCount, limitCount)
	}

	overflowContrib := selectedCount > 0 && selected.Name == overflow2.Name
	forecastContrib := selectedCount > 0 && selected.Name == forecastExcess2.Name
	baselineContrib := selectedCount > 0 && selected.Name == baseline.Name

	debug := BaselineDebugInfo{
		PowerwallSOC:  input.PowerwallSOC,
		ACFreqCurrent: input.ACFrequency,
		ACFreqP100:    input.ACFreqP100_5Min,
		Modes: []ModeState{
			{Name: overflow2.Name, Watts: overflow2.Watts, Contributing: overflowContrib},
			{Name: forecastExcess2.Name, Watts: forecastExcess2.Watts, Contributing: forecastContrib},
			{Name: baseline.Name, Watts: baseline.Watts, Contributing: baselineContrib},
		},
	}

	return selectedCount, debug
}

// baselineInverterControl manages Battery 2 inverters using baseline + overflow/forecast strategy.
func baselineInverterControl(
	ctx context.Context,
	inputChan <-chan BaselineInput,
	config BaselineInverterConfig,
	sender *MQTTSender,
	debugChan chan<- BaselineDebugInfo,
) {
	log.Println("Baseline inverter control started")

	b2Count := len(config.Battery2.Inverters)

	state := &BaselineInverterState{
		overflow2: BatteryOverflowState{
			Hysteresis: governor.NewSteppedHysteresis(
				b2Count, true,
				config.OverflowSOCTurnOnStart, config.OverflowSOCTurnOnEnd,
				config.OverflowSOCTurnOffStart, config.OverflowSOCTurnOffEnd,
			),
		},
		gridOffSolarMax:    governor.NewRollingMinMax(60),
		battery2VoltageMin: governor.NewRollingMinMax(15),
		socLimit2:          governor.NewSteppedHysteresis(b2Count, true, 15, 25, 12.5, 22.5),
		powerCutAllow2:     governor.NewSteppedHysteresis(1, true, 53, 53, 47, 47),
		lowVoltage2: governor.NewSteppedHysteresis(
			b2Count, true,
			config.LowVoltageTurnOnStart, config.LowVoltageTurnOnEnd,
			config.LowVoltageTurnOffStart, config.LowVoltageTurnOffEnd,
		),
	}
	state.socLimit2.Current = b2Count
	state.lowVoltage2.Current = b2Count

	for {
		select {
		case input := <-inputChan:
			desiredCount, debugInfo := selectBaselineMode(input, config, state)

			// Low voltage limit using 15-minute rolling minimum
			state.battery2VoltageMin.Update(input.Battery2Voltage)
			b2VoltMin := state.battery2VoltageMin.Min()
			prevMaxInv := state.lowVoltage2.Current
			maxByVoltage := state.lowVoltage2.Update(b2VoltMin)
			if maxByVoltage != prevMaxInv {
				log.Printf("Battery 2: voltage limit changed %d→%d (15m min %.2fV)\n",
					prevMaxInv, maxByVoltage, b2VoltMin)
			}
			desiredCount = min(desiredCount, maxByVoltage)
			debugInfo.Battery2LowVoltage = maxByVoltage < b2Count
			debugInfo.Battery2VoltageMin = b2VoltMin
			debugInfo.Battery2VoltageMaxInv = maxByVoltage

			// Expecting power cuts: conserve around 50% SOC, grid-on only
			if input.ExpectingPowerCuts && input.GridAvailable {
				blocked := state.powerCutAllow2.Update(input.Battery2SOC) == 0
				if blocked {
					desiredCount = 0
					if debugInfo.SafetyReason == "" {
						debugInfo.SafetyReason = "Expecting power cuts (battery < 50%)"
					}
				}
			}

			if debugChan != nil {
				select {
				case debugChan <- debugInfo:
				default:
				}
			}

			changed := applyInverterChanges(input.InverterStates, config.Battery2.Inverters, sender, desiredCount)
			if changed {
				log.Printf("Baseline inverter control: B2=%d (%.0fW)\n",
					desiredCount, float64(desiredCount)*config.WattsPerInverter)
			}

		case <-ctx.Done():
			log.Println("Baseline inverter control stopped")
			return
		}
	}
}
