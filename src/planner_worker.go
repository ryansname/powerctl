package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ryansname/powerctl/src/governor"
	"github.com/ryansname/powerctl/src/planner"
)

// The planner runs in shadow: it plans every plannerInterval and publishes the
// plan and why, but controls nothing yet. See docs/strategy-planner.md.

const (
	plannerInterval = 10 * time.Minute
	plannerSlot     = 10 * time.Minute

	TopicPlannerState      = "powerctl/planner/state"
	TopicPlannerAttributes = "powerctl/planner/attributes"

	topicCarChargeLimit   = "homeassistant/number/plb942_fleet_charge_limit/state"
	topicCarPluggedIn     = "homeassistant/binary_sensor/plb942_fleet_charge_cable/state"
	topicCarChargerPower  = "homeassistant/sensor/plb942_fleet_charging_power/state" // W: a template helper on the Fleet device, volts × amps (Fleet's own power is whole kW)
	topicCarCharging      = "homeassistant/sensor/plb942_fleet_charging/state"     // "charging", "stopped", "complete", ...
	topicCarAwake         = "homeassistant/binary_sensor/plb942_fleet_status/state" // off: asleep, which a charging car never is
	topicMinerLoad        = "homeassistant/sensor/miner1_cur_load/state"
	topicSolcastTomorrow  = "homeassistant/sensor/solcast_pv_forecast_forecast_tomorrow/detailedForecast"
	topicSolcastDay3      = "homeassistant/sensor/solcast_pv_forecast_forecast_day_3/detailedForecast"
	topicBattery3SOC      = "homeassistant/sensor/battery_3_state_of_charge/state"
	topicGridStatus       = "homeassistant/binary_sensor/home_sweet_home_grid_status_2/state"
	topicCarBatterySOC    = "homeassistant/sensor/plb942_fleet_battery_level/state"
	plannerSettingPrefix  = "powerctl_planner_"
	plannerUnservedNZDkWh = 10.0   // keeping the lights on beats everything
	plannerFallbackLoadW  = 1000.0 // before the profile has any history for a slot
	plannerLoadNowTau     = 10 * time.Minute
)

// Per-array multipliers on the single-site Solcast forecast: the 75th percentile
// of actual ÷ forecast daily energy over Oct–Dec 2026. Curtailment (Solar 5 and
// Solar 2 often, the others sometimes) only ever lowers the actual, so the median
// reads low; the upper tail is inflated by days sunnier than forecast. Array kWp
// ÷ the Solcast site's kWp would be the principled replacement.
const (
	solarMultiplier1  = 3.18
	solarMultiplier2  = 4.15
	solarMultiplier34 = 4.64
	solarMultiplier5  = 4.00
)

const (
	unitNZD       = "NZD"
	unitNZDPerKWh = "NZD/kWh"
)

// plannerSetting is a planner weight or setting exposed as an HA number on the
// Powerctl Planner device (so names omit "Planner") and persisted with the other
// control state. HA numbers have no description field, so desc is published as
// an attribute and shows in the entity's more-info dialog.
type plannerSetting struct {
	key, name, unit, icon string
	min, max, step, def   float64
	desc                  string
}

// The planner minimises the total dollars over the plan: import paid, minus
// export earned, minus the value of energy put into the car and the miner, plus
// PW2 wear and miner changes, minus the value of energy still stored when the
// plan ends. Most settings are the prices in that sum; the margins only break
// near-ties. The car's are SOC points instead: its prices come from the tariff,
// so they sit either side of import and export wherever those move.
//
// Mining's starting value is from 2026's FPPS payouts, which held at
// 6.06e-5 BTC per (TH/s·day) × T of difficulty to within ±0.4% all year. On
// Standard (82 TH/s at 1,360W) at 145T difficulty that is 1.05e-6 BTC/kWh, or
// $0.09/kWh at NZD 87k per BTC. It halves with the 2028 block-reward halving.
var plannerSettings = []plannerSetting{
	{"car_grid_below", "Car Grid Charge Below", "%", "mdi:car-electric", 0, 100, 5, 20,
		"Below this the car is worth just over the night import price, so it buys at night to get here. Above it, it charges only from what would otherwise be sold or thrown away."},
	{"car_solar_below", "Car Solar Charge Below", "%", "mdi:solar-power", 0, 100, 5, 90,
		"Up to this the car is worth more than selling (falling from the peak to the base export price), so surplus goes into it. Above it, worth less than selling and falling to $0 at 100%, it only takes power that would be curtailed. Stopping up here costs no Car Stop Cost."},
	{"pw2_wear", "PW2 Wear Cost", unitNZDPerKWh, "mdi:battery-sync", 0, 0.5, 0.01, 0.05,
		"Cost of every kWh into or out of the Powerwall. B3 has none, so this is what makes the planner use B3 first."},
	{"mining_value", "Mining Value", unitNZDPerKWh, "mdi:bitcoin", 0, 1, 0.01, 0.09,
		"What a kWh into the miner earns; it follows BTC/NZD, so update it as that moves. Below the export price the miner only runs on energy that can't be sold."},
	{"miner_transition", "Miner Change Cost", unitNZD, "mdi:thermometer-alert", 0, 5, 0.1, 0.5,
		"Charged each time the miner changes mode, for thermal cycling: the full amount for Off to Standard, less for smaller steps."},
	{"miner_hurdle", "Miner Start Margin", unitNZD, "mdi:pickaxe", 0, 5, 0.1, 0.5,
		"At a decision point the miner only runs if the plan with it running beats the plan with it off by at least this much. A marginal call means off."},
	{"hold_margin", "Plan Hold Margin", unitNZD, "mdi:pin", 0, 1, 0.01, 0.05,
		"What B3 is doing is kept unless a change beats it by at least this much: now against the previous plan, and each later slot against the one before, so near-ties don't flicker. Moving to Half or Match is always free."},
	{"car_stop", "Car Stop Cost", unitNZD, "mdi:car-off", 0, 5, 0.05, 0.25,
		"Charged for stopping the car while it's plugged in and short of its limit, so it charges in runs. Stopping when full is free, and so is the first stop of a car that started by itself."},
	{"load_percentile", "Load Forecast Percentile", "%", "mdi:home-lightning-bolt", 50, 95, 5, 75,
		"For each 10-minute slot, which percentile of the last 28 days' house load (excluding miner and car; weekdays and weekends apart) to plan for. 50 is a typical day; higher plans for a busier house and keeps more in reserve."},
	{"load_blend_hours", "Current Load Blend Hours", "h", "mdi:chart-timeline-variant", 0, 12, 0.5, 3,
		"The load forecast starts at what the house is drawing now (10-minute average) and moves in a straight line to the historical forecast over this many hours, so an all-night AC or a quiet evening is planned for. 0 uses the history alone."},
	{"outage_hours", "Assumed Outage Length", "h", "mdi:transmission-tower-off", 1, 24, 1, 6,
		"While the grid is down, or Expecting Power Cuts is on, plan as if the grid stays down for this long from now."},
	{"miner_morning_hour", "Miner Morning Decision Hour", "h", "mdi:weather-sunset-up", 0, 23, 1, 9,
		"Hour of the morning decision point, the only time besides the evening one the miner may change mode (an outage stops it at once)."},
	{"miner_evening_hour", "Miner Evening Decision Hour", "h", "mdi:weather-sunset-down", 0, 23, 1, 21,
		"Hour of the evening decision point."},
	{"b2_capacity", "B2 Effective Capacity", "kWh", "mdi:battery-alert-variant", 1, 9.5, 0.25, 4.75,
		"What Battery 2 really holds (a bad cell has taken part of its 9.5 kWh). Used to predict when B2 fills and overflows."},
	{"car_capacity", "Car Battery Capacity", "kWh", "mdi:car-battery", 10, 120, 1, 75,
		"Turns the car's charge percentage into kWh still wanted."},
}

// retiredPlannerSettings are setting keys since renamed; their HA entities are
// deleted on announce.
var retiredPlannerSettings = []string{
	"storage_tomorrow", "storage_beyond", "mining_fraction", "mining_export_multiplier", "load_pessimism",
	"storage_needed", "storage_surplus", // the horizon now runs far enough that the end value doesn't steer it
	"pw2_high_penalty", // built in, and only while expecting power cuts with the grid up
	"car_value", "car_value_empty", "car_value_solar", // now the car's value bands
}

func (s plannerSetting) id() string { return plannerSettingPrefix + s.key }

// stateTopic is outside homeassistant/ so HA statestream, which republishes an
// entity's state on homeassistant/number/<entity_id>/state, can never land on it:
// where the entity_id matched, its copies raced powerctl's echoes.
func (s plannerSetting) stateTopic() string   { return "powerctl/planner/settings/" + s.key + "/state" }
func (s plannerSetting) commandTopic() string { return "powerctl/number/" + s.id() + "/set" }
func (s plannerSetting) attributesTopic() string {
	return "powerctl/planner/settings/" + s.key + "/attributes"
}

// plannerDurableEntries persists every planner setting like the other control
// entities: the TOML file is the source of truth and seeds startup.
func plannerDurableEntries() []durableEntry {
	out := make([]durableEntry, len(plannerSettings))
	for i, s := range plannerSettings {
		out[i] = durableEntry{Key: s.id(), StateTopic: s.stateTopic(), Kind: kindFloat, Fallback: formatSetting(s.def)}
	}
	return out
}

func formatSetting(v float64) string { return fmt.Sprintf("%g", v) }

// plannerCommandUnset seeds each setting's command topic: HA only publishes
// there when someone changes a value, so without a seed it would hold the
// startup gate shut. It doesn't parse as a number, so it never echoes.
const plannerCommandUnset = "none"

// PlannerCommandSeeds returns the startup seeds for the settings' command topics.
func PlannerCommandSeeds() []SensorMessage {
	out := make([]SensorMessage, len(plannerSettings))
	for i, st := range plannerSettings {
		out[i] = SensorMessage{Topic: st.commandTopic(), Value: plannerCommandUnset}
	}
	return out
}

// echoPlannerCommands publishes each setting's newly commanded value (clamped to
// its range) to its state topic, as a device would; the state store persists it
// from there. last holds the values already echoed, by setting key.
func echoPlannerCommands(d DisplayData, last map[string]float64, sender *MQTTSender) {
	for _, st := range plannerSettings {
		cmd, ok := d.TopicData[st.commandTopic()].(*FloatTopicData)
		if !ok {
			continue
		}
		if prev, seen := last[st.key]; seen && prev == clamp(cmd.Current, st.min, st.max) {
			continue
		}
		v := clamp(cmd.Current, st.min, st.max)
		last[st.key] = v
		sender.Send(MQTTMessage{Topic: st.stateTopic(), Payload: []byte(formatSetting(v)), QoS: 1})
	}
}

// PlannerTopics returns the topics the planner reads beyond those other workers
// already subscribe to.
func PlannerTopics() []string {
	topics := []string{
		topicCarChargeLimit, topicCarPluggedIn, topicCarChargerPower, topicCarAwake, topicMinerLoad,
		topicSolcastTomorrow, topicSolcastDay3, topicBattery3SOC, topicGridStatus, topicCarBatterySOC,
		topicHouseLoadPower2, TopicSolcastDetailedForecast, TopicBattery2Energy,
		PowerwallSOCTopic, TopicMinerWorkmode, TopicExpectingPowerCutsState, TopicPlannerActiveState,
	}
	topics = append(topics, CarControlTopics()...)
	for _, s := range plannerSettings {
		topics = append(topics, s.stateTopic(), s.commandTopic())
	}
	return topics
}

// plannerSnapshot is everything the planner reads from DisplayData at one moment.
type plannerSnapshot struct {
	settings         map[string]float64
	b3SOC, pwSOC     float64
	b2Wh             float64
	carSOC, carLimit float64
	carPluggedIn     bool
	gridUp           bool
	expectingCuts    bool
	miner            planner.Miner
	today, tomorrow  governor.ForecastPeriods
	day3             governor.ForecastPeriods
	houseW, minerW   float64
	carW             float64
	b3CapacityWh     float64
	loadNowW         float64 // base load, 10-min average; the start of the load forecast
	prevSteps        []planner.PlanStep
	forced           peakForce
}

// plannerPeakBudgetWh is the most a forced PW2 discharge gives in one peak: PW2
// can't last a whole one, so the discharge stops this far below where it began.
const plannerPeakBudgetWh = 5500

const plannerVoteSource = "planner"

// peakForce is where PW2 was when the planner's discharge vote first went on in
// the peak starting at window, and whether its budget is spent.
type peakForce struct {
	window  time.Time
	startWh float64
	// spent latches for the rest of the window: PW2 at its floor soaks B3's
	// export, so its SOC dithers across the floor, and each crossing stopped and
	// restarted the discharge (2026-12-17: 8 mode flips 08:03–08:45).
	spent bool
}

// peakStart is the start of the peak window containing t: 07:00 or 17:00.
func peakStart(t time.Time) time.Time {
	lt := t.Local()
	h := 17
	if lt.Hour() < 12 {
		h = 7
	}
	y, m, d := lt.Date()
	return time.Date(y, m, d, h, 0, 0, 0, time.Local)
}

// peakFloor is where a forced discharge in the peak starting at w stops: the
// budget below where PW2 began it, or will begin it by the previous plan
// (where that plan starts forcing in the window, else the window's start),
// failing both is now.
func (s plannerSnapshot) peakFloor(w time.Time, pwNowWh float64) float64 {
	start := pwNowWh
	if s.forced.window.Equal(w) {
		start = s.forced.startWh
	} else {
		atStart := false
		for _, st := range s.prevSteps {
			if !peakStart(st.Start).Equal(w) || CurrentTariff(st.Start) != TariffPeak {
				continue
			}
			if !atStart || st.Action.PWForce {
				start, atStart = st.State.PWWh, true
			}
			if st.Action.PWForce {
				break
			}
		}
	}
	return start - plannerPeakBudgetWh
}

// peakVote is the planner's vote on discharging PW2: on while the planner is
// active, its fresh plan forces this peak and PW2 is above the peak's floor.
// force records where PW2 was when the vote first went on this peak.
func peakVote(now time.Time, active bool, a plannerAction, pwWh, reserveWh float64, force *peakForce) (DischargeVote, string) {
	plan, ok := a.fresh(now)
	switch {
	case !active:
		return VoteNoOpinion, "planner inactive"
	case !ok:
		return VoteNoOpinion, "no fresh plan"
	case CurrentTariff(now) != TariffPeak || !plan.PWForce:
		return VoteNoOpinion, "plan doesn't force this peak"
	}
	if w := peakStart(now); !force.window.Equal(w) {
		*force = peakForce{window: w, startWh: pwWh}
	}
	floor := max(reserveWh, force.startWh-plannerPeakBudgetWh)
	if force.spent || pwWh <= floor {
		force.spent = true
		return VoteNoOpinion, "peak budget spent"
	}
	return VoteOn, fmt.Sprintf("peak export, %.1f kWh to go", (pwWh-floor)/1000)
}

// plannerSettingsFrom reads every planner setting from DisplayData by key.
func plannerSettingsFrom(d DisplayData) map[string]float64 {
	out := make(map[string]float64, len(plannerSettings))
	for _, st := range plannerSettings {
		out[st.key] = d.GetFloat(st.stateTopic()).Current
	}
	return out
}

// HACK, all of the car-asleep handling: Tesla Fleet polls ~10 min and skips a
// sleeping car, so a charge that finishes between polls keeps its last reading
// until the car next wakes (2026-12-21: charging 3.7kW at 99% for 3h after it
// ended at 16:28). A charging car never sleeps, so asleep is used to correct
// the stale readings. Drop these once the car streams (Fleet Telemetry).

// carChargerPowerW is the car's charging power, 0 while it sleeps.
func carChargerPowerW(d DisplayData) float64 {
	if !d.GetBoolean(topicCarAwake) {
		return 0
	}
	return d.GetFloat(topicCarChargerPower).Current
}

// carFullMarginPct is how close to its limit a charge that stopped unseen must
// have been to count as finished.
const carFullMarginPct = 2.0

// carSOC is the car's SOC, or its limit if it fell asleep still reading as
// charging near it: the charge reached the limit unseen, and planning to charge
// a car that is full would wake it for commands that can't take.
func carSOC(d DisplayData) float64 {
	soc, limit := d.GetFloat(topicCarBatterySOC).Current, d.GetFloat(topicCarChargeLimit).Current
	if !d.GetBoolean(topicCarAwake) && d.GetString(topicCarCharging) == "charging" && soc >= limit-carFullMarginPct {
		return max(soc, limit)
	}
	return soc
}

func takePlannerSnapshot(d DisplayData, b3CapacityWh, loadNowW float64) plannerSnapshot {
	s := plannerSnapshot{
		settings:      plannerSettingsFrom(d),
		b3SOC:         d.GetFloat(topicBattery3SOC).Current,
		pwSOC:         d.GetFloat(PowerwallSOCTopic).Current,
		b2Wh:          d.GetFloat(TopicBattery2Energy).Current,
		carSOC:        carSOC(d),
		carLimit:      d.GetFloat(topicCarChargeLimit).Current,
		carPluggedIn:  d.GetBoolean(topicCarPluggedIn) && d.GetString(topicCarLocation) == "home",
		gridUp:        d.GetBoolean(topicGridStatus),
		expectingCuts: d.GetBoolean(TopicExpectingPowerCutsState),
		miner:         minerFromWorkmode(d.GetString(TopicMinerWorkmode)),
		houseW:        d.GetFloat(topicHouseLoadPower2).Current,
		minerW:        d.GetFloat(topicMinerLoad).Current,
		carW:          carChargerPowerW(d),
		b3CapacityWh:  b3CapacityWh,
		loadNowW:      loadNowW,
	}
	s.today = forecastOrEmpty(d, TopicSolcastDetailedForecast)
	s.tomorrow = forecastOrEmpty(d, topicSolcastTomorrow)
	s.day3 = forecastOrEmpty(d, topicSolcastDay3)
	return s
}

// forecastOrEmpty parses a Solcast detailedForecast topic, treating a missing or
// malformed one as no forecast rather than panicking the worker.
func forecastOrEmpty(d DisplayData, topic string) governor.ForecastPeriods {
	var f governor.ForecastPeriods
	if err := json.Unmarshal([]byte(d.GetString(topic)), &f); err != nil {
		return nil
	}
	return f
}

func minerFromWorkmode(mode string) planner.Miner {
	switch mode {
	case WorkmodeSuper, WorkmodeStandard:
		return planner.MinerStandard
	case WorkmodeEco:
		return planner.MinerEco
	default:
		return planner.MinerOff
	}
}

// plannerProblem is one solve's complete input.
type plannerProblem struct {
	params  planner.Params
	weights planner.Weights
	horizon []planner.PlanSlot
	state   planner.State
	miner   planner.Miner
}

// buildPlannerProblem turns a snapshot into a horizon from now to 06:00 three
// days on: Solcast's today, tomorrow and day 3, plus day 3's night. Ending after
// a whole forecast night means what's left stored at the end no longer steers the
// first slot (tested: valuing it at $0 or $0.40 changed nothing, where ending a
// day earlier it moved the next 12h by 8kWh), so it is simply valued at export.
func buildPlannerProblem(s plannerSnapshot, lp *LoadProfile, now time.Time) plannerProblem {
	hours := plannerSlot.Hours()
	p := planner.DefaultParams(hours)
	p.B3CapacityWh = s.b3CapacityWh
	p.B3FloorWh = 0.10 * s.b3CapacityWh
	p.CarCapacityWh = s.settings["car_capacity"] * 1000
	p.CarLimitWh = s.carLimit / 100 * p.CarCapacityWh
	set := s.settings
	p.CarGridSOC, p.CarSolarSOC = set["car_grid_below"]/100, max(set["car_grid_below"], set["car_solar_below"])/100

	start := now.Truncate(plannerSlot)
	y, m, d := now.Local().Date()
	end := time.Date(y, m, d+3, 6, 0, 0, 0, time.Local)
	n := int(end.Sub(start) / plannerSlot)

	periods := append(append(append(governor.ForecastPeriods{}, s.today...), s.tomorrow...), s.day3...)
	outageUntil := time.Time{}
	if !s.gridUp || s.expectingCuts {
		outageUntil = now.Add(time.Duration(set["outage_hours"] * float64(time.Hour)))
	}
	morning, evening := int(set["miner_morning_hour"]), int(set["miner_evening_hour"])

	historical := func(t time.Time) float64 {
		if w, ok := lp.Forecast(t, set["load_percentile"]); ok {
			return w
		}
		return plannerFallbackLoadW
	}
	// Load starts at what the house is drawing now and moves in a straight line
	// to the historical forecast over load_blend_hours: whether tonight is an
	// all-night-AC night is better told by now than by the last 28 days.
	loadOffset := s.loadNowW - historical(start)
	blendHours := set["load_blend_hours"]

	h := make([]planner.PlanSlot, n)
	b2Slots := make([]planner.B2Slot, n)
	for i := range h {
		t := start.Add(time.Duration(i) * plannerSlot)
		siteKW := periods.GetCurrentGeneration(t)
		load := historical(t)
		if blendHours > 0 {
			load = max(0, load+loadOffset*max(0, 1-t.Sub(start).Hours()/blendHours))
		}
		lt := t.Local()
		peak := CurrentTariff(t) == TariffPeak
		floor := 0.0
		if peak {
			floor = s.peakFloor(peakStart(t), s.pwSOC/100*p.PWCapacityWh)
		}
		h[i] = planner.PlanSlot{
			Start: t,
			Slot: planner.Slot{
				Solar1W:        siteKW * 1000 * solarMultiplier1,
				Solar2W:        siteKW * 1000 * solarMultiplier2,
				Solar34W:       siteKW * 1000 * solarMultiplier34,
				BaseLoadW:      load,
				CarPluggedIn:   s.carPluggedIn,
				PWForceFloorWh: floor,
				GridDown:       t.Before(outageUntil),
			},
			ImportPrice:   ImportPrice(t),
			ExportPrice:   ExportPrice(t),
			MiningPrice:   set["mining_value"],
			MinerDecision: lt.Minute() == 0 && (lt.Hour() == morning || lt.Hour() == evening),
			PWPeak:        peak,
		}
		b2Slots[i] = planner.B2Slot{Start: t, Solar5W: siteKW * 1000 * solarMultiplier5, Solar1W: h[i].Solar1W}
	}

	b2Cap := set["b2_capacity"] * 1000
	b2Out, _ := planner.B2Trajectory(planner.DefaultB2Params(hours, b2Cap), min(s.b2Wh, b2Cap), b2Slots)
	for i := range h {
		h[i].B2W = b2Out[i]
	}

	carShort := 0.0
	if s.carLimit > s.carSOC {
		carShort = (s.carLimit - s.carSOC) / 100 * set["car_capacity"] * 1000
	}

	return plannerProblem{
		params: p,
		weights: planner.Weights{
			// The car's bands at the tariff: just over the night import, then
			// over export (peak to base), then under it.
			CarGrid:         importNightNZD + 0.02,
			CarSolarHi:      exportPeakNZD,
			CarSolarLo:      exportBaseNZD + 0.01,
			CarSpare:        exportBaseNZD - 0.01,
			CarStop:         set["car_stop"],
			PWWear:          set["pw2_wear"],
			Unserved:        plannerUnservedNZDkWh,
			StorageValue:    exportBaseNZD, // what's left at the end could at least be sold
			MinerTransition: set["miner_transition"],
			MinerHurdle:     set["miner_hurdle"],
			HoldMargin:      set["hold_margin"],
		},
		horizon: coarsenHorizon(h),
		state: planner.State{
			B3Wh:       s.b3SOC / 100 * s.b3CapacityWh,
			PWWh:       s.pwSOC / 100 * p.PWCapacityWh,
			CarShortWh: carShort,
		},
		miner: s.miner,
	}
}

// plannerTiers sets how long slots are by how far out they start: the near
// hours at full resolution, coarser after. Only slot 0 is acted on and the plan
// is redone every 10 min, so far slots only need to steer the near ones.
var plannerTiers = []struct {
	from time.Duration
	slot time.Duration
}{
	{0, plannerSlot},
	{6 * time.Hour, 30 * time.Minute},
	{24 * time.Hour, time.Hour},
}

// coarsenHorizon merges the 10-min horizon into the tiers' slot lengths,
// averaging the powers. A merged slot starts on a multiple of its length (so
// it lines up with peaks and price changes) and never mixes slots that differ
// in anything that isn't averaged; until one fits, slots stay at 10 min.
func coarsenHorizon(h []planner.PlanSlot) []planner.PlanSlot {
	if len(h) == 0 {
		return h
	}
	out := make([]planner.PlanSlot, 0, len(h))
	for i := 0; i < len(h); {
		x := h[i]
		slot := plannerSlot
		for _, tier := range plannerTiers {
			if x.Start.Sub(h[0].Start) >= tier.from {
				slot = tier.slot
			}
		}
		n := int(slot / plannerSlot)
		if n <= 1 || !x.Start.Truncate(slot).Equal(x.Start) || i+n > len(h) || !mergeable(h[i:i+n]) {
			out = append(out, x)
			i++
			continue
		}
		m := x
		m.Solar1W, m.Solar2W, m.Solar34W, m.B2W, m.BaseLoadW = 0, 0, 0, 0, 0
		for _, y := range h[i : i+n] {
			m.Solar1W += y.Solar1W / float64(n)
			m.Solar2W += y.Solar2W / float64(n)
			m.Solar34W += y.Solar34W / float64(n)
			m.B2W += y.B2W / float64(n)
			m.BaseLoadW += y.BaseLoadW / float64(n)
		}
		m.Hours = slot.Hours()
		out = append(out, m)
		i += n
	}
	return out
}

// mergeable reports whether these slots agree on everything coarsenHorizon
// doesn't average. A miner decision may only open the merged slot.
func mergeable(xs []planner.PlanSlot) bool {
	a := xs[0]
	for _, b := range xs[1:] {
		if b.MinerDecision || b.GridDown != a.GridDown || b.PWPeak != a.PWPeak ||
			b.CarPluggedIn != a.CarPluggedIn || b.PWForceFloorWh != a.PWForceFloorWh ||
			b.ImportPrice != a.ImportPrice || b.ExportPrice != a.ExportPrice || b.MiningPrice != a.MiningPrice {
			return false
		}
	}
	return true
}

// replanTrigger decides when to plan: on the fixed cadence, and as soon as the
// settings or the outage assumption (grid status, expecting cuts) differ from
// those the last plan used.
type replanTrigger struct {
	nextRun   time.Time
	plannedOn map[string]float64 // settings the last plan used; nil before the first
	outage    plannerOutage
}

// plannerOutage is what the plan assumes about the grid.
type plannerOutage struct{ gridUp, expectingCuts bool }

func outageOf(s plannerSnapshot) plannerOutage { return plannerOutage{s.gridUp, s.expectingCuts} }

// due reports whether a plan should start now from snap.
func (r *replanTrigger) due(now time.Time, snap plannerSnapshot) bool {
	return r.plannedOn == nil || !now.Before(r.nextRun) ||
		!maps.Equal(snap.settings, r.plannedOn) || outageOf(snap) != r.outage
}

// planned records that a plan started now from snap.
func (r *replanTrigger) planned(snap plannerSnapshot, now time.Time) {
	r.plannedOn, r.outage = snap.settings, outageOf(snap)
	r.nextRun = now.Truncate(plannerInterval).Add(plannerInterval)
}

// plannerWorker keeps the base-load profile up to date and plans on a fixed
// cadence, and on the next reading after a setting or the grid changes, solving off the
// main loop so a slow solve never stalls the readings. A changed setting is
// planned from its command straight away rather than after the echo returns.
// Each plan's first-slot action goes to the dynamic controller on actionOut,
// and while the planner is active it votes PW2's peak discharge into votes.
func plannerWorker(
	ctx context.Context,
	dataChan <-chan DisplayData,
	actionOut chan<- plannerAction,
	votes chan<- DischargeRequest,
	sender *MQTTSender,
	profilePath string,
	b3CapacityWh float64,
) {
	log.Println("Planner worker started (shadow)")
	lp := loadLoadProfile(profilePath)

	type result struct {
		plan      planner.Plan
		took      time.Duration
		problem   plannerProblem
		plannedAt time.Time
	}
	results := make(chan result, 1)
	running := false
	var lastAction *planner.Action // the previous plan's first-slot choice, held when marginal
	var lastPlanned plannerAction
	var car carControl
	var carWhy string
	var lastSteps []planner.PlanStep
	var forced peakForce
	var sentVote, sentReason = DischargeVote(-1), ""
	reserveWh := planner.DefaultParams(plannerSlot.Hours()).PWReserveWh
	pwCapWh := planner.DefaultParams(plannerSlot.Hours()).PWCapacityWh
	loadNow := governor.NewEMA(plannerLoadNowTau)
	var latest *DisplayData
	var trigger replanTrigger
	echoed := map[string]float64{}

	maybePlan := func(now time.Time) {
		if latest == nil || running {
			return
		}
		snap := takePlannerSnapshot(*latest, b3CapacityWh, loadNow.Value())
		maps.Copy(snap.settings, echoed) // commands not yet back as state
		snap.prevSteps, snap.forced = lastSteps, forced
		if !trigger.due(now, snap) {
			return
		}
		trigger.planned(snap, now)
		problem := buildPlannerProblem(snap, lp, now)
		prev := lastAction
		running = true
		go func() {
			start := time.Now()
			plan := planner.Solve(
				problem.params,
				problem.weights,
				planner.DefaultGrid,
				problem.horizon,
				problem.state,
				problem.miner,
				prev,
			)
			select {
			case results <- result{plan: plan, took: time.Since(start), problem: problem, plannedAt: now}:
			case <-ctx.Done():
			}
		}()
	}

	for {
		select {
		case data := <-dataChan:
			now := time.Now()
			latest = &data
			base := data.GetFloat(topicHouseLoadPower2).Current -
				data.GetFloat(topicMinerLoad).Current -
				carChargerPowerW(data)
			loadNow.Update(max(0, base))
			if lp.Add(now, max(0, base)) {
				lp.save(profilePath)
			}
			echoPlannerCommands(data, echoed, sender)
			want, reason := peakVote(now, data.GetBoolean(TopicPlannerActiveState), lastPlanned,
				data.GetFloat(PowerwallSOCTopic).Current/100*pwCapWh, reserveWh, &forced)
			if want != sentVote || reason != sentReason {
				select {
				case votes <- DischargeRequest{Source: plannerVoteSource, Want: want, Reason: reason}:
					sentVote, sentReason = want, reason
				case <-ctx.Done():
					return
				}
			}
			cmds, why := car.step(now, lastPlanned, extractCarInput(data))
			if why != carWhy {
				log.Printf("Car control: %s\n", why)
				carWhy = why
			}
			for _, c := range cmds {
				log.Printf("Car control: %s\n", c)
				sender.CallService(c.domain, c.service, c.entity, c.data)
			}
			maybePlan(now)

		case r := <-results:
			running = false
			if len(r.plan.Steps) > 0 {
				a := r.plan.Steps[0].Action
				lastAction = &a
				lastPlanned = newPlannerAction(a, r.plannedAt)
				lastSteps = r.plan.Steps
				select {
				case actionOut <- lastPlanned:
				case <-ctx.Done():
					return
				}
			}
			publishPlan(sender, r.plan, r.problem, r.took)
			maybePlan(time.Now()) // a setting may have changed mid-solve

		case <-ctx.Done():
			log.Println("Planner worker stopped")
			return
		}
	}
}

// actionLabel is a compact human label for an action.
func actionLabel(a planner.Action) string {
	var label string
	switch {
	case a.Mode != planner.Fixed:
		label = a.Mode.String()
		if a.AbsorbW > 0 {
			label += fmt.Sprintf(" / charge %.0fW", a.AbsorbW)
		}
	case a.SetW > 0:
		label = fmt.Sprintf("Charge %.0fW", a.SetW)
	case a.SetW < 0:
		label = fmt.Sprintf("Discharge %.0fW", -a.SetW)
	default:
		label = "Idle"
	}
	if a.Car != planner.CarOff {
		label += " +car " + a.Car.String()
	}
	if a.Miner != planner.MinerOff {
		label += " miner " + a.Miner.String()
	}
	if a.PWForce {
		label += " +PW2 export"
	}
	return label
}

// whatAltWouldDo says, in money, how alt would differ from chosen over the up to
// three terms that separate them most: what it would gain, then what it would
// lose, e.g. "Eco would earn $0.92 mining but lose $1.40 of export".
func whatAltWouldDo(alt, chosen planner.Breakdown, altLabel string, future [2]string) string {
	terms := []struct {
		diff        float64 // alt minus chosen, as a cost: negative is in alt's favour
		gain, loses string
	}{
		{alt.Import - chosen.Import, "import %s less", "import %s more"},
		{alt.Export - chosen.Export, "sell %s more", "lose %s of export"},
		{alt.Car - chosen.Car, "put %s more into the car", "put %s less into the car"},
		{alt.Mining - chosen.Mining, "earn %s mining", "earn %s less mining"},
		{alt.PWWear - chosen.PWWear, "save %s PW2 wear", "add %s PW2 wear"},
		{alt.Unserved - chosen.Unserved, "leave %s less load unserved", "leave %s of load unserved"},
		{alt.Miner - chosen.Miner, "save %s of miner changes", "add %s of miner changes"},
		{alt.CarStop - chosen.CarStop, "save %s of stopping the car early", "add %s stopping the car early"},
		{alt.Future - chosen.Future, future[0], future[1]},
	}
	sort.SliceStable(terms, func(i, j int) bool { return math.Abs(terms[i].diff) > math.Abs(terms[j].diff) })
	var gains, losses []string
	for _, t := range terms[:3] {
		amount := fmt.Sprintf("$%.2f", math.Abs(t.diff))
		switch {
		case math.Abs(t.diff) < 0.005:
		case t.diff < 0:
			gains = append(gains, fmt.Sprintf(t.gain, amount))
		default:
			losses = append(losses, fmt.Sprintf(t.loses, amount))
		}
	}
	and := func(parts []string) string {
		if len(parts) < 2 {
			return strings.Join(parts, "")
		}
		return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
	}
	switch {
	case len(gains) > 0 && len(losses) > 0:
		return fmt.Sprintf("%s would %s but %s", altLabel, and(gains), and(losses))
	case len(losses) > 0:
		return fmt.Sprintf("%s would %s", altLabel, and(losses))
	case len(gains) > 0:
		return fmt.Sprintf("%s would %s", altLabel, and(gains))
	}
	return altLabel + " would come out the same"
}

// planReason explains what B3 is doing in the first slot, against leaving it
// idle, or plainly as held when the previous plan's choice was kept.
func planReason(p planner.Plan, margin float64) string {
	c, idle := p.Chosen, p.Idle
	if p.Held {
		return fmt.Sprintf("%s (holding: %s would be only $%.2f better, under the $%.2f margin)",
			actionLabel(c.Action), actionLabel(p.Better.Action), c.Total()-p.Better.Total(), margin)
	}
	diff := idle.Total() - c.Total()
	if diff < 0.005 {
		return actionLabel(c.Action) + " (no better than Idle this slot)"
	}
	return fmt.Sprintf("%s: $%.2f better than Idle (%s)", actionLabel(c.Action), diff,
		whatAltWouldDo(idle, c, "Idle", [2]string{"save %s later", "cost %s more later"}))
}

// minerReason explains the plan's next miner decision against the best other
// mode, each summed over the rest of the plan.
func minerReason(p planner.Plan, hurdle float64) string {
	mc := p.Miner
	if mc == nil {
		return "No miner decision in the plan"
	}
	c, alt := mc.Chosen, mc.Alt
	at := mc.Start.Format("Mon 15:04")
	diff := alt.Total() - c.Total()
	if diff < 0 {
		return fmt.Sprintf("%s %s: %s would be only $%.2f better, under the $%.2f hurdle",
			at, c.Action.Miner, alt.Action.Miner, -diff, hurdle)
	}
	return fmt.Sprintf("%s %s: $%.2f better than %s over the plan (%s)",
		at, c.Action.Miner, diff, alt.Action.Miner,
		whatAltWouldDo(alt, c, alt.Action.Miner.String(), [2]string{"leave %s more stored", "leave %s less stored"}))
}

func publishPlan(sender *MQTTSender, p planner.Plan, problem plannerProblem, took time.Duration) {
	if len(p.Steps) == 0 {
		return
	}
	state, _ := json.Marshal(map[string]string{
		"mode":         actionLabel(p.Steps[0].Action),
		"reason":       planReason(p, problem.weights.HoldMargin),
		"miner_reason": minerReason(p, problem.weights.MinerHurdle),
	})

	// Published at 10 min throughout: a longer slot repeats its action and
	// powers, and the stored energy runs in a line to the next slot's.
	var modes []string
	var b3, pw, mp2, miner, car []float64
	kw := func(w float64) float64 { return math.Round(w/100) / 10 }
	var imp, exp, cost float64
	for i, st := range p.Steps {
		end := st.State
		if i+1 < len(p.Steps) {
			end = p.Steps[i+1].State
		}
		n := max(1, int(math.Round(st.Hours/plannerSlot.Hours())))
		for k := range n {
			f := float64(k) / float64(n)
			modes = append(modes, actionLabel(st.Action))
			b3 = append(b3, math.Round((st.State.B3Wh+f*(end.B3Wh-st.State.B3Wh))/100)/10)
			pw = append(pw, math.Round((st.State.PWWh+f*(end.PWWh-st.State.PWWh))/100)/10)
			mp2 = append(mp2, kw(st.Flows.MP2W)) // + charging B3, − discharging
			miner = append(miner, kw(st.Flows.MinerWh/st.Hours))
			car = append(car, kw(st.Flows.CarWh/st.Hours))
		}
		imp += st.Flows.ImportWh
		exp += st.Flows.ExportWh
		cost += st.Cost.Total()
	}
	attrs, _ := json.Marshal(map[string]any{
		"start":         p.Steps[0].Start.Format(time.RFC3339),
		"slot_minutes":  int(plannerSlot / time.Minute),
		"mode":          modes,
		"b3_kwh":        b3,
		"pw2_kwh":       pw,
		"mp2_kw":        mp2,
		"miner_kw":      miner,
		"car_kw":        car,
		"import_kwh":    math.Round(imp) / 1000,
		"export_kwh":    math.Round(exp) / 1000,
		"cost_nzd":      math.Round(cost*100) / 100,
		"car_short_kwh": math.Round(problem.state.CarShortWh/100) / 10,
		"solve_ms":      took.Milliseconds(),
	})
	sender.Send(MQTTMessage{Topic: TopicPlannerAttributes, Payload: attrs, QoS: 0})
	sender.Send(MQTTMessage{Topic: TopicPlannerState, Payload: state, QoS: 0})
}
