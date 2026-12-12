package main

import (
	"encoding/json"
	"time"

	"github.com/ryansname/powerctl/src/governor"
)

// DynamicInputConfig holds the topics needed to extract DynamicInput from DisplayData.
type DynamicInputConfig struct {
	HouseLoadTopic            string
	Solar1PowerTopic          string
	Solar2PowerTopic          string
	Inverter1to9PowerTopics   []string
	MultiplusACPowerTopic     string
	MultiplusACInVoltageTopic string
	MultiplusACInFreqTopic    string
	SitePowerTopic            string
	Battery3SOCTopic          string
	GridStatusTopic           string
	PowerwallSOCTopic         string
	PowerwallSOCAvailTopic    string // internal flag, not subscribed (see availabilityFlagTopics)
	DynamicAutoTopic          string
	MultiplusSetpointCmdTopic string
	CarChargingEnabledTopic   string
	CarChargingActiveTopic    string
	CarBatterySOCTopic        string
	CarBattery3CutoffTopic    string
	Solar34PowerTopics        []string
	Battery3DCCurrentTopic    string
	Battery3CCLTopic          string
	Battery3CVLTopic          string
	Battery3VoltageTopic      string
	Solar3BatteryCurrentTopic string
	Solar4BatteryCurrentTopic string
	PowerhouseNetPowerTopic   string
	ForecastRemainingTopic    string
	DetailedForecastTopic     string
	PlannerActionTopic        string
	PlannerActiveTopic        string
	Battery3CapacityWh        float64 // static config, not a topic
	SolarMultiplier           float64 // static config, not a topic
}

// DynamicInput holds extracted values for the dynamic inverter controller.
type DynamicInput struct {
	HouseLoad             float64
	Solar1Power           float64
	Solar2Power           float64
	Inverter1to9Power     float64
	MultiplusACPower      float64
	Battery3SOC           float64
	GridAvailable         bool
	PowerwallSOC          float64
	PowerwallSOCAvailable bool // false while the bridge reports the SOC unavailable
	DynamicAutoEnabled    bool
	MultiplusSetpointCmd  float64
	CarChargingEnabled    bool
	CarChargingActive     bool
	CarBatterySOC         float64
	CarBattery3Cutoff     float64
	Tariff                Tariff
	Rebate                bool
	Solar34Power          float64 // combined Solar 3 + Solar 4 generation (W)
	Battery3ChargeCurrent float64 // A, actual battery charge current (always >= 0)
	Battery3CCL           float64 // A, BMS charge current limit
	Battery3CVL           float64 // V, BMS charge voltage limit
	Battery3Voltage       float64 // V
	Solar3BatteryCurrent  float64 // A
	Solar4BatteryCurrent  float64 // A
	PowerhouseNetPower    float64 // W, actual flow across the powerhouse↔house cable
	// MultiplusACInVoltage is grid voltage as the Multiplus measures it: fast
	// (~2s) but quantised to a ~1V lattice. Used raw — the voltage limit only
	// needs to know whether to throttle, and latency matters more than precision.
	MultiplusACInVoltage float64 // V
	// MultiplusACInFrequency is grid frequency as the Multiplus measures it:
	// sub-second, 0.1Hz resolution.
	MultiplusACInFrequency float64 // Hz
	// SitePower is whole-house flow at the grid meter: POSITIVE = importing,
	// NEGATIVE = exporting (the convention sankey/config.go already encodes, where
	// "Selling Back" is this sensor multiplied by -1). Includes the Multiplus's own
	// output; exportLimitConstraint strips that back out.
	SitePower           float64 // W, grid meter (+ve import, -ve export)
	ForecastRemainingWh float64 // Wh of solar forecast remaining today (statsWorker converts kWh→Wh)
	DetailedForecast    governor.ForecastPeriods
	Battery3CapacityWh  float64 // static config
	SolarMultiplier     float64 // static config; scales Solcast forecast to B3 arrays
	Plan                plannerAction // the planner's current action (zero until one arrives)
	PlannerActive       bool          // powerctl_planner_active: a fresh plan drives B3
}

// Tariff classifies the current time-of-use band for Vector's residential plan.
type Tariff int

const (
	TariffNight   Tariff = iota // 23:00-07:00 every day
	TariffOffpeak               // Weekdays 11:00-17:00, 21:00-23:00; weekends 07:00-23:00
	TariffPeak                  // Weekdays 07:00-11:00, 17:00-21:00
)

func (t Tariff) String() string {
	switch t {
	case TariffNight:
		return "Night"
	case TariffOffpeak:
		return "Offpeak"
	case TariffPeak:
		return "Peak"
	default:
		return "?"
	}
}

// CurrentTariff classifies t into Vector's Night/Offpeak/Peak band (local time).
func CurrentTariff(t time.Time) Tariff {
	t = t.Local()
	h := t.Hour()
	if h < 7 || h >= 23 {
		return TariffNight
	}
	wd := t.Weekday()
	if wd == time.Saturday || wd == time.Sunday {
		return TariffOffpeak
	}
	if (h >= 7 && h < 11) || (h >= 17 && h < 21) {
		return TariffPeak
	}
	return TariffOffpeak
}

// InRebateWindow reports whether t falls in Vector's 5.24c/kWh export rebate window:
// mornings 07:00-11:00 in Jun/Jul/Aug, evenings 17:00-22:00 in May-Sep. Local time.
// The rebate applies every day but is nulled by the base off-peak rate on weekends.
func InRebateWindow(t time.Time) bool {
	t = t.Local()
	h := t.Hour()
	m := t.Month()
	if h >= 7 && h < 11 {
		return m == time.June || m == time.July || m == time.August
	}
	if h >= 17 && h < 22 {
		return m >= time.May && m <= time.September
	}
	return false
}

// Octopus/Vector prices, NZD/kWh. The Powerwall's tariff (buildOctopusTariff) and
// the planner both read these, so they can't drift apart.
const (
	importPeakNZD    = 0.42
	importOffpeakNZD = 0.34
	importNightNZD   = 0.22
	exportPeakNZD    = 0.19
	exportBaseNZD    = 0.14
	exportRebateNZD  = 0.0524 // Vector rebate, weekdays in InRebateWindow
)

// ImportPrice is what a kWh bought at t costs.
func ImportPrice(t time.Time) float64 {
	switch CurrentTariff(t) {
	case TariffPeak:
		return importPeakNZD
	case TariffOffpeak:
		return importOffpeakNZD
	default:
		return importNightNZD
	}
}

// ExportPrice is what a kWh sold at t earns. The rebate only applies on
// weekdays: weekends are off-peak all day.
func ExportPrice(t time.Time) float64 {
	price := exportBaseNZD
	if CurrentTariff(t) == TariffPeak {
		price = exportPeakNZD
	}
	if wd := t.Local().Weekday(); wd != time.Saturday && wd != time.Sunday && InRebateWindow(t) {
		price += exportRebateNZD
	}
	return price
}

// Topics returns all MQTT topics needed by the dynamic controller.
func (c DynamicInputConfig) Topics() []string {
	topics := []string{
		c.HouseLoadTopic,
		c.Solar1PowerTopic,
		c.Solar2PowerTopic,
		c.MultiplusACPowerTopic,
		c.MultiplusACInVoltageTopic,
		c.MultiplusACInFreqTopic,
		c.SitePowerTopic,
		c.Battery3SOCTopic,
		c.GridStatusTopic,
		c.PowerwallSOCTopic,
		c.DynamicAutoTopic,
		c.MultiplusSetpointCmdTopic,
		c.CarChargingEnabledTopic,
		c.CarChargingActiveTopic,
		c.CarBatterySOCTopic,
		c.CarBattery3CutoffTopic,
		c.Battery3DCCurrentTopic,
		c.Battery3CCLTopic,
		c.Battery3CVLTopic,
		c.Battery3VoltageTopic,
		c.Solar3BatteryCurrentTopic,
		c.Solar4BatteryCurrentTopic,
		c.PowerhouseNetPowerTopic,
		c.ForecastRemainingTopic,
		c.DetailedForecastTopic,
		c.PlannerActionTopic,
		c.PlannerActiveTopic,
	}
	topics = append(topics, c.Inverter1to9PowerTopics...)
	topics = append(topics, c.Solar34PowerTopics...)
	return topics
}

// ExtractDynamicInput extracts values from DisplayData for the dynamic controller.
func ExtractDynamicInput(data DisplayData, config DynamicInputConfig) DynamicInput {
	dynamicAutoEnabled := data.GetBoolean(config.DynamicAutoTopic)
	carChargingEnabled := data.GetBoolean(config.CarChargingEnabledTopic)
	carChargingActive := data.GetBoolean(config.CarChargingActiveTopic)

	var forecast governor.ForecastPeriods
	data.GetJSON(config.DetailedForecastTopic, &forecast)
	// Not GetJSON, which panics: an unreadable plan is just stale, and the
	// rule-based strategy runs.
	var plan plannerAction
	_ = json.Unmarshal([]byte(data.GetString(config.PlannerActionTopic)), &plan)

	return DynamicInput{
		HouseLoad:             data.GetFloat(config.HouseLoadTopic).Current,
		Solar1Power:           data.GetFloat(config.Solar1PowerTopic).Current,
		Solar2Power:           data.GetFloat(config.Solar2PowerTopic).Current,
		Inverter1to9Power:     -data.SumTopics(config.Inverter1to9PowerTopics),
		MultiplusACPower:      data.GetFloat(config.MultiplusACPowerTopic).Current,
		Battery3SOC:           data.GetFloat(config.Battery3SOCTopic).Current,
		GridAvailable:         data.GetBoolean(config.GridStatusTopic),
		PowerwallSOC:          data.GetFloat(config.PowerwallSOCTopic).Current,
		PowerwallSOCAvailable: data.GetBoolean(config.PowerwallSOCAvailTopic),
		DynamicAutoEnabled:    dynamicAutoEnabled,
		MultiplusSetpointCmd:  data.GetFloat(config.MultiplusSetpointCmdTopic).Current,
		CarChargingEnabled:    carChargingEnabled,
		CarChargingActive:     carChargingActive,
		CarBatterySOC:         data.GetFloat(config.CarBatterySOCTopic).Current,
		CarBattery3Cutoff:     data.GetFloat(config.CarBattery3CutoffTopic).Current,
		Tariff:                CurrentTariff(time.Now()),
		Rebate:                InRebateWindow(time.Now()),
		Solar34Power:          data.SumTopics(config.Solar34PowerTopics),
		Battery3ChargeCurrent: max(0, data.GetFloat(config.Battery3DCCurrentTopic).Current),
		Battery3CCL:           data.GetFloat(config.Battery3CCLTopic).Current,
		Battery3CVL:           data.GetFloat(config.Battery3CVLTopic).Current,
		Battery3Voltage:       data.GetFloat(config.Battery3VoltageTopic).Current,
		Solar3BatteryCurrent:  data.GetFloat(config.Solar3BatteryCurrentTopic).Current,
		Solar4BatteryCurrent:  data.GetFloat(config.Solar4BatteryCurrentTopic).Current,
		PowerhouseNetPower:    data.GetFloat(config.PowerhouseNetPowerTopic).Current,
		// Already in W: statsWorker converts this topic via kiloToBaseUnitTopics.
		SitePower:              data.GetFloat(config.SitePowerTopic).Current,
		MultiplusACInVoltage:   data.GetFloat(config.MultiplusACInVoltageTopic).Current,
		MultiplusACInFrequency: data.GetFloat(config.MultiplusACInFreqTopic).Current,
		// Already in Wh: statsWorker converts this topic via kiloToBaseUnitTopics.
		ForecastRemainingWh: data.GetFloat(config.ForecastRemainingTopic).Current,
		DetailedForecast:    forecast,
		Battery3CapacityWh:  config.Battery3CapacityWh,
		SolarMultiplier:     config.SolarMultiplier,
		Plan:                plan,
		PlannerActive:       data.GetBoolean(config.PlannerActiveTopic),
	}
}
