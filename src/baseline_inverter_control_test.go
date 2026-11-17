package main

import (
	"testing"
	"time"

	"github.com/ryansname/powerctl/src/governor"
	"github.com/stretchr/testify/assert"
)

func makeTestBaselineConfig() BaselineInverterConfig {
	inverters := []InverterInfo{
		{EntityID: "switch.inv1", StateTopic: "ha/switch/inv1/state"},
		{EntityID: "switch.inv2", StateTopic: "ha/switch/inv2/state"},
		{EntityID: "switch.inv3", StateTopic: "ha/switch/inv3/state"},
	}
	group := BatteryInverterGroup{
		Name:                 "Battery 2",
		Inverters:            inverters,
		ChargeStateTopic:     testTopicB2Charge,
		SOCTopic:             testTopicB2SOC,
		BatteryVoltageTopic:  testTopicB2Volt,
		CapacityWh:           9500,
		SolarMultiplier:      3.9,
		AvailableEnergyTopic: testTopicB2Energy,
	}
	return BaselineInverterConfig{
		Battery2:                group,
		WattsPerInverter:        255.0,
		MaxTransferPower:        5000.0,
		OverflowSOCTurnOffStart: 98.5,
		OverflowSOCTurnOffEnd:   95.0,
		OverflowSOCTurnOnStart:  95.75,
		OverflowSOCTurnOnEnd:    99.5,
		LowVoltageTurnOnStart:   52.0,
		LowVoltageTurnOnEnd:     53.0,
		LowVoltageTurnOffStart:  50.75,
		LowVoltageTurnOffEnd:    52.0,
	}
}

func makeBlankBaselineState(config BaselineInverterConfig) *BaselineInverterState {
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
	return state
}

// makeBaselineInput returns a sensible default BaselineInput for tests.
// Individual fields can be overridden per-test.
func makeBaselineInput() BaselineInput {
	return BaselineInput{
		Battery2SOC:         80.0,
		Battery2ChargeState: "Bulk Charging",
		Battery2Voltage:     51.5,
		Battery2EnergyWh:    8000,
		Solar1Power:         0,
		Solar1P90_15Min:     0,
		Solar2Power:         0,
		GridAvailable:       true,
		ACFrequency:         50.0,
		ACFreqP100_5Min:     50.0,
		ForecastRemainingWh: 0,
		DetailedForecast:    governor.ForecastPeriods{},
		InverterStates:      []bool{false, false, false},
		Battery3CCL:         150.0,
		PowerwallSOC:        50.0,
		ExpectingPowerCuts:  false,
		Now:                 atLocal(12, 0), // day window: baseline latch stays released
	}
}

// findMode returns the ModeState with the given name, or nil if not found.
func findMode(modes []ModeState, name string) *ModeState {
	for i := range modes {
		if modes[i].Name == name {
			return &modes[i]
		}
	}
	return nil
}

// atLocal returns today's local time at hh:mm.
func atLocal(hh, mm int) time.Time {
	y, m, d := time.Now().Date()
	return time.Date(y, m, d, hh, mm, 0, 0, time.Local)
}

// --- calculateBaseline tests ---

// latchStep is one reading fed to the baseline latch.
type latchStep struct {
	hh, mm      int
	chargeState string
	solar5      float64
}

// runLatch feeds steps through a fresh latch and returns the watts after each.
func runLatch(steps ...latchStep) []float64 {
	state := makeBlankBaselineState(makeTestBaselineConfig())
	out := make([]float64, len(steps))
	for i, st := range steps {
		input := makeBaselineInput()
		input.Now = atLocal(st.hh, st.mm)
		input.Battery2ChargeState = st.chargeState
		input.Battery2SolarPower = st.solar5
		out[i] = calculateBaseline(input, 255, state).Watts
	}
	return out
}

const notCharging = "Not charging"

func TestCalculateBaseline_EngagesAt1700(t *testing.T) {
	assert.Equal(t, []float64{0, 510}, runLatch(
		latchStep{16, 59, bulkChargingState, 900},
		latchStep{17, 0, bulkChargingState, 900}, // still generating: engages on time alone
	))
}

func TestCalculateBaseline_EngagesOnFloat(t *testing.T) {
	assert.Equal(t, []float64{0, 510}, runLatch(
		latchStep{10, 0, "Absorption Charging", 1500},
		latchStep{11, 9, floatChargingState, 1500},
	))
}

func TestCalculateBaseline_ReleasesOnceBattery2ChargingInBulk(t *testing.T) {
	assert.Equal(t, []float64{510, 510, 510, 0}, runLatch(
		latchStep{22, 0, notCharging, 0},
		latchStep{4, 59, notCharging, 0},
		latchStep{7, 0, bulkChargingState, 500}, // not yet above threshold
		latchStep{8, 0, bulkChargingState, 600},
	))
}

func TestCalculateBaseline_HighSolarOutsideBulkDoesNotRelease(t *testing.T) {
	assert.Equal(t, []float64{510, 510}, runLatch(
		latchStep{22, 0, notCharging, 0},
		latchStep{9, 0, "Absorption Charging", 900},
	))
}

func TestCalculateBaseline_MorningCloudDoesNotReengage(t *testing.T) {
	assert.Equal(t, []float64{510, 0, 0}, runLatch(
		latchStep{22, 0, notCharging, 0},
		latchStep{8, 0, bulkChargingState, 600}, // released
		latchStep{10, 0, bulkChargingState, 100},
	))
}

func TestCalculateBaseline_EarlyMorningChargeDoesNotRelease(t *testing.T) {
	assert.Equal(t, []float64{510, 510}, runLatch(
		latchStep{22, 0, notCharging, 0},
		latchStep{4, 30, bulkChargingState, 600}, // still the engage window
	))
}

func TestCalculateBaseline_RestartFollowsLatchRules(t *testing.T) {
	// Restart on a cloudy morning: day window, not Float, so it stays released.
	assert.Equal(t, []float64{0}, runLatch(latchStep{10, 0, bulkChargingState, 100}))
	// Restart during the afternoon Float: engages immediately.
	assert.Equal(t, []float64{510}, runLatch(latchStep{14, 0, floatChargingState, 1500}))
	// Restart at night: engages immediately.
	assert.Equal(t, []float64{510}, runLatch(latchStep{3, 0, notCharging, 0}))
}

// --- selectBaselineMode tests ---

func TestSelectBaselineMode_HighFrequencySafety(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.ACFreqP100_5Min = 53.0

	count, debug := selectBaselineMode(input, config, state)
	assert.Equal(t, 0, count)
	assert.Equal(t, "High frequency", debug.SafetyReason)
}

func TestSelectBaselineMode_GridOffHighPowerwall(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.GridAvailable = false
	input.PowerwallSOC = 91.0

	count, debug := selectBaselineMode(input, config, state)
	assert.Equal(t, 0, count)
	assert.Equal(t, "Grid off + high Powerwall", debug.SafetyReason)
}

func TestSelectBaselineMode_BaselineContributes(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.Now = atLocal(21, 0) // evening, no solar → pair engaged

	count, debug := selectBaselineMode(input, config, state)
	assert.Equal(t, 2, count)
	assert.Empty(t, debug.SafetyReason)

	baselineMode := findMode(debug.Modes, modeBaseline)
	assert.NotNil(t, baselineMode)
	assert.InDelta(t, 510.0, baselineMode.Watts, 0.001)
	assert.True(t, baselineMode.Contributing)
}

func TestSelectBaselineMode_OverflowWins(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.Battery2ChargeState = floatChargingState
	input.Battery2SOC = 100.0
	input.Now = atLocal(21, 0) // pair engaged, but overflow wants more

	count, debug := selectBaselineMode(input, config, state)

	// Overflow at 100% SOC → all 3 inverters = 765W
	assert.Equal(t, 3, count)

	overflowMode := findMode(debug.Modes, "Overflow")
	assert.NotNil(t, overflowMode)
	assert.True(t, overflowMode.Contributing)

	baselineMode := findMode(debug.Modes, modeBaseline)
	assert.NotNil(t, baselineMode)
	assert.False(t, baselineMode.Contributing)
}

func TestSelectBaselineMode_TransferLimitApplied(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.Battery2ChargeState = floatChargingState
	input.Battery2SOC = 100.0      // Overflow → 3 inverters desired
	input.Battery3CCL = 50.0       // B3 tapering → transfer limit applies
	input.Solar1P90_15Min = 4500.0 // limit = 5000-4500 = 500W → int(500/255) = 1

	count, _ := selectBaselineMode(input, config, state)
	assert.Equal(t, 1, count)
}

func TestSelectBaselineMode_TransferLimitSkipped(t *testing.T) {
	config := makeTestBaselineConfig()
	state := makeBlankBaselineState(config)
	input := makeBaselineInput()
	input.Battery2ChargeState = floatChargingState
	input.Battery2SOC = 100.0      // Overflow → 3 inverters desired
	input.Battery3CCL = 150.0      // B3 still absorbing → transfer limit skipped
	input.Solar1P90_15Min = 4500.0 // Would normally cap to 1, but skipped

	count, _ := selectBaselineMode(input, config, state)
	assert.Equal(t, 3, count)
}
