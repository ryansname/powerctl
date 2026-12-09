package main

import (
	"time"

	"github.com/ryansname/powerctl/src/governor"
)

// BaselineInputConfig holds the topics needed to extract BaselineInput from DisplayData.
type BaselineInputConfig struct {
	Battery2SOCTopic         string
	Battery2ChargeStateTopic string
	Battery2VoltageTopic     string
	Battery2EnergyTopic      string
	Battery2SolarPowerTopics []string
	Solar1PowerTopic         string
	Solar2PowerTopic         string
	GridStatusTopic          string
	MultiplusACInFreqTopic   string
	ForecastRemainingTopic   string
	DetailedForecastTopic    string
	InverterStateTopics      []string
	Battery3CCLTopic         string
	PowerwallSOCTopic        string
	ExpectingPowerCutsTopic  string
}

// BaselineInput holds extracted values for the baseline inverter controller.
type BaselineInput struct {
	Battery2SOC         float64
	Battery2ChargeState string
	Battery2Voltage     float64
	Battery2EnergyWh    float64
	Battery2SolarPower  float64 // W, Solar 5 (Battery 2's charger)
	Solar1Power         float64
	Solar1P90_15Min     float64
	Solar2Power         float64
	GridAvailable       bool
	// MultiplusFreqP100_5Min is the highest Multiplus AC-in frequency over 5 minutes:
	// one high reading holds overflow/forecast for that long.
	MultiplusFreqP100_5Min float64
	ForecastRemainingWh    float64
	DetailedForecast       governor.ForecastPeriods
	InverterStates         []bool
	Battery3CCL            float64 // A, BMS charge current limit for Battery 3
	PowerwallSOC           float64
	ExpectingPowerCuts     bool
	Now                    time.Time
}

// Topics returns all MQTT topics needed by the baseline controller.
func (c BaselineInputConfig) Topics() []string {
	topics := []string{
		c.Battery2SOCTopic,
		c.Battery2ChargeStateTopic,
		c.Battery2VoltageTopic,
		c.Battery2EnergyTopic,
		c.Solar1PowerTopic,
		c.Solar2PowerTopic,
		c.GridStatusTopic,
		c.MultiplusACInFreqTopic,
		c.ForecastRemainingTopic,
		c.DetailedForecastTopic,
		c.Battery3CCLTopic,
		c.PowerwallSOCTopic,
		c.ExpectingPowerCutsTopic,
	}
	topics = append(topics, c.InverterStateTopics...)
	topics = append(topics, c.Battery2SolarPowerTopics...)
	return topics
}

// ExtractBaselineInput extracts values from DisplayData for the baseline controller.
func ExtractBaselineInput(data DisplayData, config BaselineInputConfig) BaselineInput {
	var forecast governor.ForecastPeriods
	data.GetJSON(config.DetailedForecastTopic, &forecast)

	states := make([]bool, len(config.InverterStateTopics))
	for i, topic := range config.InverterStateTopics {
		states[i] = data.GetBoolean(topic)
	}

	gridAvailable := data.GetBoolean(config.GridStatusTopic)
	expectingPowerCuts := data.GetBoolean(config.ExpectingPowerCutsTopic)

	return BaselineInput{
		Battery2SOC:            data.GetFloat(config.Battery2SOCTopic).Current,
		Battery2ChargeState:    data.GetString(config.Battery2ChargeStateTopic),
		Battery2Voltage:        data.GetFloat(config.Battery2VoltageTopic).Current,
		Battery2EnergyWh:       data.GetFloat(config.Battery2EnergyTopic).Current,
		Battery2SolarPower:     data.SumTopics(config.Battery2SolarPowerTopics),
		Solar1Power:            data.GetFloat(config.Solar1PowerTopic).Current,
		Solar1P90_15Min:        data.GetPercentile(config.Solar1PowerTopic, P90, Window15Min),
		Solar2Power:            data.GetFloat(config.Solar2PowerTopic).Current,
		GridAvailable:          gridAvailable,
		MultiplusFreqP100_5Min: data.GetPercentile(config.MultiplusACInFreqTopic, P100, Window5Min),
		ForecastRemainingWh:    data.GetFloat(config.ForecastRemainingTopic).Current,
		DetailedForecast:       forecast,
		InverterStates:         states,
		Battery3CCL:            data.GetFloat(config.Battery3CCLTopic).Current,
		PowerwallSOC:           data.GetFloat(config.PowerwallSOCTopic).Current,
		ExpectingPowerCuts:     expectingPowerCuts,
		Now:                    time.Now(),
	}
}
