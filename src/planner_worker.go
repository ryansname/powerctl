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

	topicCarChargeLimit   = "homeassistant/number/plb942_charge_limit/state"
	topicCarPluggedIn     = "homeassistant/binary_sensor/plb942_charger/state"
	topicCarChargerPower  = "homeassistant/sensor/plb942_charger_power/state" // kW, converted
	topicMinerLoad        = "homeassistant/sensor/miner1_cur_load/state"
	topicSolcastTomorrow  = "homeassistant/sensor/solcast_pv_forecast_forecast_tomorrow/detailedForecast"
	topicSolcastDay3      = "homeassistant/sensor/solcast_pv_forecast_forecast_day_3/detailedForecast"
	topicBattery3SOC      = "homeassistant/sensor/battery_3_state_of_charge/state"
	topicGridStatus       = "homeassistant/binary_sensor/home_sweet_home_grid_status_2/state"
	topicCarBatterySOC    = "homeassistant/sensor/plb942_battery/state"
	plannerSettingPrefix  = "powerctl_planner_"
	plannerUnservedNZDkWh = 10.0 // keeping the lights on beats everything
	plannerPWHighFrac     = 0.95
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
// near-ties. Starting values keep the stated priorities: stored energy that's
// needed (0.40) > car (0.30) > selling (0.14–0.24) > mining (0.09).
//
// Mining's starting value is from 2026's FPPS payouts, which held at
// 6.06e-5 BTC per (TH/s·day) × T of difficulty to within ±0.4% all year. On
// Standard (82 TH/s at 1,360W) at 145T difficulty that is 1.05e-6 BTC/kWh, or
// $0.09/kWh at NZD 87k per BTC. It halves with the 2028 block-reward halving.
var plannerSettings = []plannerSetting{
	{"car_value", "Car Charging Value", unitNZDPerKWh, "mdi:car-electric", 0, 1, 0.01, 0.30,
		"What a kWh into the car is worth while it is below its charge limit. Above the export price, surplus goes to the car before being sold."},
	{"storage_needed", "Stored Energy Value Needed", unitNZDPerKWh, "mdi:battery-clock", 0, 1, 0.01, 0.40,
		"What a kWh left in B3 and PW2 when the plan ends (06:00 the day after tomorrow) is worth, up to what that next day needs from storage: its morning until the solar catches up, and its night if its solar can't refill it (storage_needed_kwh on the plan). Higher keeps more in reserve."},
	{"storage_surplus", "Stored Energy Value Surplus", unitNZDPerKWh, "mdi:battery-plus", 0, 1, 0.01, 0.20,
		"What each kWh left stored at the end of the plan is worth beyond that expected shortfall. Below an export price, the planner would rather sell it."},
	{"pw2_wear", "PW2 Wear Cost", unitNZDPerKWh, "mdi:battery-sync", 0, 0.5, 0.01, 0.05,
		"Cost of every kWh into or out of the Powerwall. B3 has none, so this is what makes the planner use B3 first."},
	{"pw2_high_penalty", "PW2 Above 95% Cost", unitNZDPerKWh, "mdi:battery-arrow-up", 0, 0.5, 0.01, 0.02,
		"Cost per kWh held above 95% per hour, to keep room in the Powerwall for absorbing surplus if the grid drops."},
	{"mining_value", "Mining Value", unitNZDPerKWh, "mdi:bitcoin", 0, 1, 0.01, 0.09,
		"What a kWh into the miner earns; it follows BTC/NZD, so update it as that moves. Below the export price the miner only runs on energy that can't be sold."},
	{"miner_transition", "Miner Change Cost", unitNZD, "mdi:thermometer-alert", 0, 5, 0.1, 0.5,
		"Charged each time the miner changes mode, for thermal cycling: the full amount for Off to Standard, less for smaller steps."},
	{"miner_hurdle", "Miner Start Margin", unitNZD, "mdi:pickaxe", 0, 5, 0.1, 0.5,
		"At a decision point the miner only runs if the plan with it running beats the plan with it off by at least this much. A marginal call means off."},
	{"hold_margin", "Plan Hold Margin", unitNZD, "mdi:pin", 0, 1, 0.01, 0.05,
		"The previous plan's choice for now is kept unless the new best beats it by at least this much, so near-ties don't flip every 10 minutes."},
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
		topicCarChargeLimit, topicCarPluggedIn, topicCarChargerPower, topicMinerLoad,
		topicSolcastTomorrow, topicSolcastDay3, topicBattery3SOC, topicGridStatus, topicCarBatterySOC,
		topicHouseLoadPower2, TopicSolcastDetailedForecast, TopicBattery2Energy,
		PowerwallSOCTopic, TopicMinerWorkmode, TopicExpectingPowerCutsState,
	}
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
	day3             governor.ForecastPeriods // the day after the horizon
	houseW, minerW   float64
	carW             float64
	b3CapacityWh     float64
	loadNowW         float64 // base load, 10-min average; the start of the load forecast
}

// plannerSettingsFrom reads every planner setting from DisplayData by key.
func plannerSettingsFrom(d DisplayData) map[string]float64 {
	out := make(map[string]float64, len(plannerSettings))
	for _, st := range plannerSettings {
		out[st.key] = d.GetFloat(st.stateTopic()).Current
	}
	return out
}

func takePlannerSnapshot(d DisplayData, b3CapacityWh, loadNowW float64) plannerSnapshot {
	s := plannerSnapshot{
		settings:      plannerSettingsFrom(d),
		b3SOC:         d.GetFloat(topicBattery3SOC).Current,
		pwSOC:         d.GetFloat(PowerwallSOCTopic).Current,
		b2Wh:          d.GetFloat(TopicBattery2Energy).Current,
		carSOC:        d.GetFloat(topicCarBatterySOC).Current,
		carLimit:      d.GetFloat(topicCarChargeLimit).Current,
		carPluggedIn:  d.GetBoolean(topicCarPluggedIn),
		gridUp:        d.GetBoolean(topicGridStatus),
		expectingCuts: d.GetBoolean(TopicExpectingPowerCutsState),
		miner:         minerFromWorkmode(d.GetString(TopicMinerWorkmode)),
		houseW:        d.GetFloat(topicHouseLoadPower2).Current,
		minerW:        d.GetFloat(topicMinerLoad).Current,
		carW:          d.GetFloat(topicCarChargerPower).Current,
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

// buildPlannerProblem turns a snapshot into a horizon from now to 06:00 the day
// after tomorrow (today and tomorrow's forecast, plus the night after). Solcast's
// day 3 only values what the plan leaves stored at the end.
func buildPlannerProblem(s plannerSnapshot, lp *LoadProfile, now time.Time) plannerProblem {
	hours := plannerSlot.Hours()
	p := planner.DefaultParams(hours)
	p.B3CapacityWh = s.b3CapacityWh
	p.B3FloorWh = 0.10 * s.b3CapacityWh
	set := s.settings

	start := now.Truncate(plannerSlot)
	y, m, d := now.Local().Date()
	end := time.Date(y, m, d+2, 6, 0, 0, 0, time.Local)
	n := int(end.Sub(start) / plannerSlot)

	periods := append(append(governor.ForecastPeriods{}, s.today...), s.tomorrow...)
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
		h[i] = planner.PlanSlot{
			Start: t,
			Slot: planner.Slot{
				Solar1W:      siteKW * 1000 * solarMultiplier1,
				Solar2W:      siteKW * 1000 * solarMultiplier2,
				Solar34W:     siteKW * 1000 * solarMultiplier34,
				BaseLoadW:    load,
				CarPluggedIn: s.carPluggedIn,
				GridDown:     t.Before(outageUntil),
			},
			ImportPrice:   ImportPrice(t),
			ExportPrice:   ExportPrice(t),
			MiningPrice:   set["mining_value"],
			MinerDecision: lt.Minute() == 0 && (lt.Hour() == morning || lt.Hour() == evening),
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
			CarValue:            set["car_value"],
			PWWear:              set["pw2_wear"],
			PWHighPen:           set["pw2_high_penalty"],
			PWHighFrac:          plannerPWHighFrac,
			Unserved:            plannerUnservedNZDkWh,
			StorageTomorrow:     set["storage_needed"],
			StorageBeyond:       set["storage_surplus"],
			TomorrowShortfallWh: storageNeed(dayAfter(s.day3, h, end, historical)),
			MinerTransition:     set["miner_transition"],
			MinerHurdle:         set["miner_hurdle"],
			HoldMargin:          set["hold_margin"],
		},
		horizon: h,
		state: planner.State{
			B3Wh:       s.b3SOC / 100 * s.b3CapacityWh,
			PWWh:       s.pwSOC / 100 * p.PWCapacityWh,
			CarShortWh: carShort,
		},
		miner: s.miner,
	}
}

// dayAfter builds the 24h after the horizon ends (06:00 on Solcast's day 3) as
// slots of solar and base load, to judge what the plan should leave stored.
// Solar 5 counts through B2's inverters. Without a day-3 forecast, the last 24h
// of the horizon stand in for it.
func dayAfter(
	day3 governor.ForecastPeriods,
	h []planner.PlanSlot,
	end time.Time,
	load func(time.Time) float64,
) []planner.Slot {
	n := int(24 * time.Hour / plannerSlot)
	out := make([]planner.Slot, 0, n)
	if len(day3) == 0 {
		for _, x := range h {
			if !x.Start.Before(end.Add(-24 * time.Hour)) {
				out = append(out, x.Slot)
			}
		}
		return out
	}
	b2Eff := planner.DefaultB2Params(plannerSlot.Hours(), 0).Eff
	for i := range n {
		t := end.Add(time.Duration(i) * plannerSlot)
		siteW := day3.GetCurrentGeneration(t) * 1000
		out = append(out, planner.Slot{
			Solar1W:   siteW * solarMultiplier1,
			Solar2W:   siteW * solarMultiplier2,
			Solar34W:  siteW * solarMultiplier34,
			B2W:       siteW * solarMultiplier5 * b2Eff,
			BaseLoadW: load(t),
		})
	}
	return out
}

// storageNeed is how much stored energy those slots need at their start: the
// deepest the running balance of solar less load gets, so the least that never
// runs dry. A sunny day still needs its morning, and its night if the day can't
// refill it; netting the whole day would call that 0.
func storageNeed(slots []planner.Slot) float64 {
	var balance, deepest float64
	for _, x := range slots {
		balance += (x.Solar1W + x.Solar2W + x.Solar34W + x.B2W - x.BaseLoadW) * plannerSlot.Hours()
		deepest = min(deepest, balance)
	}
	return -deepest
}

// replanTrigger decides when to plan: on the fixed cadence, and as soon as the
// settings differ from those the last plan used.
type replanTrigger struct {
	nextRun   time.Time
	plannedOn map[string]float64 // settings the last plan used; nil before the first
}

// due reports whether a plan should start now with these settings.
func (r *replanTrigger) due(now time.Time, settings map[string]float64) bool {
	return r.plannedOn == nil || !now.Before(r.nextRun) || !maps.Equal(settings, r.plannedOn)
}

// planned records that a plan started now with these settings.
func (r *replanTrigger) planned(settings map[string]float64, now time.Time) {
	r.plannedOn = settings
	r.nextRun = now.Truncate(plannerInterval).Add(plannerInterval)
}

// plannerWorker keeps the base-load profile up to date and plans on a fixed
// cadence, and on the next reading after a setting changes, solving off the
// main loop so a slow solve never stalls the readings. A changed setting is
// planned from its command straight away rather than after the echo returns.
// Each plan's first-slot action goes to the dynamic controller on actionOut.
func plannerWorker(
	ctx context.Context,
	dataChan <-chan DisplayData,
	actionOut chan<- plannerAction,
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
		if !trigger.due(now, snap.settings) {
			return
		}
		trigger.planned(snap.settings, now)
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
				data.GetFloat(topicCarChargerPower).Current
			loadNow.Update(max(0, base))
			if lp.Add(now, max(0, base)) {
				lp.save(profilePath)
			}
			echoPlannerCommands(data, echoed, sender)
			maybePlan(now)

		case r := <-results:
			running = false
			if len(r.plan.Steps) > 0 {
				a := r.plan.Steps[0].Action
				lastAction = &a
				select {
				case actionOut <- newPlannerAction(a, r.plannedAt):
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
	if a.Car {
		label += " +car"
	}
	if a.Miner != planner.MinerOff {
		label += " miner " + a.Miner.String()
	}
	return label
}

// costTerms lists the up to three cost terms that most separate alt from
// chosen, as alt minus chosen: positive favours the choice.
func costTerms(alt, chosen planner.Breakdown, future string) string {
	terms := []struct {
		name string
		diff float64
	}{
		{"import", alt.Import - chosen.Import},
		{"export", alt.Export - chosen.Export},
		{"car", alt.Car - chosen.Car},
		{"mining", alt.Mining - chosen.Mining},
		{"PW2 wear", alt.PWWear - chosen.PWWear},
		{"PW2 >95%", alt.PWHigh - chosen.PWHigh},
		{"unserved", alt.Unserved - chosen.Unserved},
		{"miner change", alt.Miner - chosen.Miner},
		{future, alt.Future - chosen.Future},
	}
	sort.SliceStable(terms, func(i, j int) bool { return math.Abs(terms[i].diff) > math.Abs(terms[j].diff) })
	var parts []string
	for _, t := range terms[:3] {
		if math.Abs(t.diff) >= 0.005 {
			parts = append(parts, fmt.Sprintf("%s %+.2f", t.name, t.diff))
		}
	}
	return strings.Join(parts, ", ")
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
	return fmt.Sprintf("%s: $%.2f better than Idle (%s)", actionLabel(c.Action), diff, costTerms(idle, c, "later"))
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
		at, c.Action.Miner, diff, alt.Action.Miner, costTerms(alt, c, "stored"))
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

	n := len(p.Steps)
	modes, b3, pw := make([]string, n), make([]float64, n), make([]float64, n)
	mp2, miner, car := make([]float64, n), make([]float64, n), make([]float64, n)
	kw := func(w float64) float64 { return math.Round(w/100) / 10 }
	var imp, exp, cost float64
	for i, st := range p.Steps {
		modes[i] = actionLabel(st.Action)
		b3[i] = math.Round(st.State.B3Wh/100) / 10
		pw[i] = math.Round(st.State.PWWh/100) / 10
		mp2[i] = kw(st.Flows.MP2W) // + charging B3, − discharging
		miner[i] = kw(st.Flows.MinerWh / plannerSlot.Hours())
		car[i] = kw(st.Flows.CarWh / plannerSlot.Hours())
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
		// what Stored Energy Value Needed applies to; Surplus applies beyond it
		"storage_needed_kwh": math.Round(problem.weights.TomorrowShortfallWh/100) / 10,
		"solve_ms":      took.Milliseconds(),
	})
	sender.Send(MQTTMessage{Topic: TopicPlannerAttributes, Payload: attrs, QoS: 0})
	sender.Send(MQTTMessage{Topic: TopicPlannerState, Payload: state, QoS: 0})
}
