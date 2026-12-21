package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func makeFloatTopic(v float64) *FloatTopicData { return &FloatTopicData{Current: v} }
func makeBoolTopic(v bool, raw string) *BooleanTopicData {
	return &BooleanTopicData{Current: v, Raw: raw}
}
func makeStringTopic(v string) *StringTopicData { return &StringTopicData{Current: v} }

const (
	testTopicB2SOC    = "b2soc"
	testTopicB2Charge = "b2charge"
	testTopicB2Volt   = "b2volt"
	testTopicB2Energy = "b2energy"
	testTopicGrid     = "grid"
	testTopicB3SOC    = "b3soc"
	testTopicB3CCL    = "b3ccl"
	testTopicSolar1   = "solar1"
	testTopicSolar2   = "solar2"
	testTopicLoad     = "load"
	testTopicPWSOC    = "pwsoc"
)

func makeBaselineDisplayData() (DisplayData, BaselineInputConfig) {
	config := BaselineInputConfig{
		Battery2SOCTopic:         testTopicB2SOC,
		Battery2ChargeStateTopic: testTopicB2Charge,
		Battery2VoltageTopic:     testTopicB2Volt,
		Battery2EnergyTopic:      testTopicB2Energy,
		Battery2SolarPowerTopics: []string{"solar5p"},
		Solar1PowerTopic:         testTopicSolar1,
		GridStatusTopic:          testTopicGrid,
		MultiplusACInFreqTopic:   "mpfreq",
		ForecastRemainingTopic:   "forecastwh",
		DetailedForecastTopic:    "forecast",
		InverterStateTopics:      []string{"inv1", "inv2", "inv3"},
		Battery3CCLTopic:         testTopicB3CCL,
		PowerwallSOCTopic:        testTopicPWSOC,
		ExpectingPowerCutsTopic:  "powercuts",
	}

	mpFreqKey := PercentileKey{Topic: "mpfreq", Percentile: P100, Window: Window5Min}
	solar1P90Key := PercentileKey{Topic: config.Solar1PowerTopic, Percentile: P90, Window: Window15Min}
	data := DisplayData{
		TopicData: map[string]any{
			testTopicB2SOC:    makeFloatTopic(87.5),
			testTopicB2Charge: makeStringTopic("Float Charging"),
			testTopicB2Volt:   makeFloatTopic(52.1),
			testTopicB2Energy: makeFloatTopic(8500),
			"solar5p":         makeFloatTopic(650),
			testTopicSolar1:   makeFloatTopic(1200),
			testTopicSolar2:   makeFloatTopic(800),
			testTopicLoad:     makeFloatTopic(1500),
			testTopicGrid:     makeBoolTopic(true, "on"),
			"forecastwh":      makeFloatTopic(12000), // already Wh (statsWorker converts upstream)
			"forecast":        makeStringTopic("[]"),
			"inv1":            makeBoolTopic(true, "on"),
			"inv2":            makeBoolTopic(false, "off"),
			"inv3":            makeBoolTopic(true, "on"),
			testTopicB3CCL:    makeFloatTopic(120.0),
			testTopicPWSOC:    makeFloatTopic(45.0),
			"powercuts":       makeBoolTopic(false, "off"),
		},
		Percentiles: map[PercentileKey]float64{
			mpFreqKey:    50.36,
			solar1P90Key: 900.0,
		},
	}
	return data, config
}

func TestExtractBaselineInput(t *testing.T) {
	data, config := makeBaselineDisplayData()
	input := ExtractBaselineInput(data, config)

	assert.InDelta(t, 87.5, input.Battery2SOC, 0.001)
	assert.Equal(t, "Float Charging", input.Battery2ChargeState)
	assert.InDelta(t, 52.1, input.Battery2Voltage, 0.001)
	assert.InDelta(t, 8500.0, input.Battery2EnergyWh, 0.001)
	assert.InDelta(t, 650.0, input.Battery2SolarPower, 0.001)
	assert.InDelta(t, 900.0, input.Solar1P90_15Min, 0.001)
	assert.True(t, input.GridAvailable)
	assert.InDelta(t, 50.36, input.MultiplusFreqP100_5Min, 0.001)
	assert.InDelta(t, 12000.0, input.ForecastRemainingWh, 0.001)
	assert.Empty(t, input.DetailedForecast)
	assert.Equal(t, []bool{true, false, true}, input.InverterStates)
	assert.InDelta(t, 120.0, input.Battery3CCL, 0.001)
	assert.InDelta(t, 45.0, input.PowerwallSOC, 0.001)
	assert.False(t, input.ExpectingPowerCuts)
}

func TestExtractBaselineInput_ExpectingPowerCuts(t *testing.T) {
	data, config := makeBaselineDisplayData()
	data.TopicData["powercuts"] = makeBoolTopic(true, "on")
	input := ExtractBaselineInput(data, config)
	assert.True(t, input.ExpectingPowerCuts)
}

func makeDynamicDisplayData() (DisplayData, DynamicInputConfig) {
	config := DynamicInputConfig{
		HouseLoadTopic:          testTopicLoad,
		Solar1PowerTopic:        testTopicSolar1,
		Solar2PowerTopic:        testTopicSolar2,
		Inverter1to9PowerTopics: []string{"inv1p", "inv2p", "inv3p"},
		MultiplusACPowerTopic:   "multiplusac",
		Battery3SOCTopic:        testTopicB3SOC,
		MultiplusACInFreqTopic:  "multiplusfreq",
		GridStatusTopic:         testTopicGrid,
		PowerwallSOCTopic:       testTopicPWSOC,
		PowerwallSOCAvailTopic:  "pwsocavail",
		ForecastRemainingTopic:  "forecastremaining",
		DetailedForecastTopic:   "detailedforecast",
		Battery3CapacityWh:      43500,
		SolarMultiplier:         3.9,
	}

	data := DisplayData{
		TopicData: map[string]any{
			testTopicLoad:       makeFloatTopic(2000),
			testTopicSolar1:     makeFloatTopic(1500),
			testTopicSolar2:     makeFloatTopic(600),
			"inv1p":             makeFloatTopic(-255),
			"inv2p":             makeFloatTopic(-255),
			"inv3p":             makeFloatTopic(-510),
			"multiplusac":       makeFloatTopic(-800),
			testTopicB3SOC:      makeFloatTopic(65.0),
			"multiplusfreq":     makeFloatTopic(50.1),
			testTopicGrid:       makeBoolTopic(true, "on"),
			testTopicPWSOC:      makeFloatTopic(88.0),
			"pwsocavail":        makeBoolTopic(true, "on"),
			"forecastremaining": makeFloatTopic(2500), // already Wh (statsWorker converts upstream)
			"detailedforecast":  makeStringTopic("[]"),
		},
	}
	return data, config
}

func TestExtractDynamicInput(t *testing.T) {
	data, config := makeDynamicDisplayData()
	input := ExtractDynamicInput(data, config)

	assert.InDelta(t, 2000.0, input.HouseLoad, 0.001)
	assert.InDelta(t, 1500.0, input.Solar1Power, 0.001)
	assert.InDelta(t, 600.0, input.Solar2Power, 0.001)
	assert.InDelta(t, 1020.0, input.Inverter1to9Power, 0.001) // 255+255+510
	assert.InDelta(t, -800.0, input.MultiplusACPower, 0.001)
	assert.InDelta(t, 65.0, input.Battery3SOC, 0.001)
	assert.InDelta(t, 50.1, input.MultiplusACInFrequency, 0.001)
	assert.True(t, input.GridAvailable)
	assert.InDelta(t, 88.0, input.PowerwallSOC, 0.001)
	assert.True(t, input.PowerwallSOCAvailable)
	assert.InDelta(t, 2500.0, input.ForecastRemainingWh, 0.001) // Wh, passed through
	assert.InDelta(t, 43500.0, input.Battery3CapacityWh, 0.001)
	assert.InDelta(t, 3.9, input.SolarMultiplier, 0.001)
}

func TestImportPrice(t *testing.T) {
	assert.InDelta(t, importPeakNZD, ImportPrice(time.Date(2026, 12, 14, 8, 0, 0, 0, time.Local)), 1e-9)     // Mon morning
	assert.InDelta(t, importOffpeakNZD, ImportPrice(time.Date(2026, 12, 14, 13, 0, 0, 0, time.Local)), 1e-9) // Mon midday
	assert.InDelta(t, importOffpeakNZD, ImportPrice(time.Date(2026, 12, 13, 8, 0, 0, 0, time.Local)), 1e-9)  // Sun morning
	assert.InDelta(t, importNightNZD, ImportPrice(time.Date(2026, 12, 14, 2, 0, 0, 0, time.Local)), 1e-9)
}

func TestExportPrice(t *testing.T) {
	assert.InDelta(t, exportPeakNZD, ExportPrice(time.Date(2026, 12, 14, 18, 0, 0, 0, time.Local)), 1e-9) // summer peak, no rebate
	assert.InDelta(t, exportBaseNZD, ExportPrice(time.Date(2026, 12, 14, 13, 0, 0, 0, time.Local)), 1e-9) // midday
	assert.InDelta(t, 0.2424, ExportPrice(time.Date(2026, 7, 13, 8, 0, 0, 0, time.Local)), 1e-9)          // winter Mon morning, rebated
	assert.InDelta(t, 0.1924, ExportPrice(time.Date(2026, 7, 13, 21, 30, 0, 0, time.Local)), 1e-9)        // rebate past the peak
	assert.InDelta(t, exportBaseNZD, ExportPrice(time.Date(2026, 7, 12, 18, 0, 0, 0, time.Local)), 1e-9)  // winter Sun: no rebate
}

// A sleeping car isn't charging: Fleet's last poll of a finished charge stands.
func TestCarChargingGatedOnAwake(t *testing.T) {
	data, config := makeDynamicDisplayData()
	config.CarChargingActiveTopic, config.CarAwakeTopic = topicCarCharging, topicCarAwake
	data.TopicData[topicCarCharging] = makeStringTopic("charging")
	data.TopicData[topicCarChargerPower] = makeFloatTopic(3664)

	data.TopicData[topicCarAwake] = makeBoolTopic(true, "on")
	assert.True(t, ExtractDynamicInput(data, config).CarChargingActive)
	assert.InDelta(t, 3664.0, carChargerPowerW(data), 0.001)

	data.TopicData[topicCarAwake] = makeBoolTopic(false, "off")
	assert.False(t, ExtractDynamicInput(data, config).CarChargingActive)
	assert.InDelta(t, 0.0, carChargerPowerW(data), 0.001)
}

// A car that fell asleep reading as charging near its limit finished unseen.
func TestCarSOCFullWhenAsleepMidCharge(t *testing.T) {
	data := DisplayData{TopicData: map[string]any{
		topicCarBatterySOC:  makeFloatTopic(99),
		topicCarChargeLimit: makeFloatTopic(100),
		topicCarCharging:    makeStringTopic("charging"),
		topicCarAwake:       makeBoolTopic(true, "on"),
	}}
	assert.InDelta(t, 99.0, carSOC(data), 0.001)

	data.TopicData[topicCarAwake] = makeBoolTopic(false, "off")
	assert.InDelta(t, 100.0, carSOC(data), 0.001)

	data.TopicData[topicCarBatterySOC] = makeFloatTopic(90) // stopped short: something else
	assert.InDelta(t, 90.0, carSOC(data), 0.001)

	data.TopicData[topicCarBatterySOC] = makeFloatTopic(99)
	data.TopicData[topicCarCharging] = makeStringTopic("stopped")
	assert.InDelta(t, 99.0, carSOC(data), 0.001)
}
