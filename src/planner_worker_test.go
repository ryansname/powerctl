package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/ryansname/powerctl/src/governor"
	"github.com/ryansname/powerctl/src/planner"
)

func TestLoadProfile_SlotMeansAndPercentiles(t *testing.T) {
	lp := newLoadProfile()
	// Five Mondays at 08:00 with base loads 1000..5000W, each held for the slot.
	for week := 0; week < 5; week++ {
		start := time.Date(2026, 11, 2+7*week, 8, 0, 0, 0, time.Local)
		for s := 0; s <= 600; s += 5 {
			lp.Add(start.Add(time.Duration(s)*time.Second), float64(1000*(week+1)))
		}
	}
	monday := time.Date(2026, 12, 7, 8, 5, 0, 0, time.Local)
	w, ok := lp.Forecast(monday, 50)
	require.True(t, ok)
	assert.InDelta(t, 3000, w, 1)
	w, _ = lp.Forecast(monday, 75)
	assert.InDelta(t, 4000, w, 1)

	_, ok = lp.Forecast(time.Date(2026, 12, 7, 14, 0, 0, 0, time.Local), 50)
	assert.False(t, ok, "no history for that slot")
}

func TestLoadProfile_WeekendsFallBackToAllDays(t *testing.T) {
	lp := newLoadProfile()
	start := time.Date(2026, 11, 2, 8, 0, 0, 0, time.Local) // Monday
	for s := 0; s <= 600; s += 5 {
		lp.Add(start.Add(time.Duration(s)*time.Second), 2000)
	}
	lp.Add(start.Add(20*time.Minute), 0)                                     // close the slot
	w, ok := lp.Forecast(time.Date(2026, 11, 7, 8, 0, 0, 0, time.Local), 50) // Saturday
	require.True(t, ok)
	assert.InDelta(t, 2000, w, 1)
}

func TestLoadProfile_PersistsAndPrunes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "load_profile.json")
	lp := newLoadProfile()
	old := time.Date(2026, 10, 1, 8, 0, 0, 0, time.Local)
	recent := time.Date(2026, 12, 1, 8, 0, 0, 0, time.Local)
	for _, start := range []time.Time{old, recent} {
		for s := 0; s <= 600; s += 5 {
			lp.Add(start.Add(time.Duration(s)*time.Second), 1500)
		}
	}
	lp.Add(recent.Add(20*time.Minute), 0)
	lp.save(path)

	got := loadLoadProfile(path)
	assert.Contains(t, got.Days, "2026-12-01")
	assert.NotContains(t, got.Days, "2026-10-01", "older than the window")
}

func plannerTestSnapshot() plannerSnapshot {
	settings := map[string]float64{}
	for _, st := range plannerSettings {
		settings[st.key] = st.def
	}
	return plannerSnapshot{
		settings:     settings,
		b3SOC:        50,
		pwSOC:        60,
		b2Wh:         3000,
		carSOC:       60,
		carLimit:     80,
		carPluggedIn: true,
		gridUp:       true,
		b3CapacityWh: 43500,
		loadNowW:     plannerFallbackLoadW, // matches the empty profile: no blend
	}
}

func TestBuildPlannerProblem_HorizonRunsTo6amTheDayAfterTomorrow(t *testing.T) {
	now := time.Date(2026, 12, 14, 13, 7, 0, 0, time.Local)
	pr := buildPlannerProblem(plannerTestSnapshot(), newLoadProfile(), now)

	assert.Equal(t, time.Date(2026, 12, 14, 13, 0, 0, 0, time.Local), pr.horizon[0].Start)
	last := pr.horizon[len(pr.horizon)-1].Start
	assert.Equal(t, time.Date(2026, 12, 16, 5, 50, 0, 0, time.Local), last)
	assert.InDelta(t, 0.2*75000, pr.state.CarShortWh, 1e-6)
	assert.InDelta(t, 21750, pr.state.B3Wh, 1e-6)
}

func TestBuildPlannerProblem_PricesAndMinerDecisions(t *testing.T) {
	now := time.Date(2026, 12, 14, 8, 0, 0, 0, time.Local) // Monday
	pr := buildPlannerProblem(plannerTestSnapshot(), newLoadProfile(), now)

	first := pr.horizon[0]
	assert.InDelta(t, importPeakNZD, first.ImportPrice, 1e-9)
	assert.InDelta(t, 0.09, first.MiningPrice, 1e-9)
	var decisions []string
	for _, x := range pr.horizon {
		if x.MinerDecision {
			decisions = append(decisions, x.Start.Format("02 15:04"))
		}
	}
	assert.Equal(t, []string{"14 09:00", "14 21:00", "15 09:00", "15 21:00"}, decisions)
}

func TestBuildPlannerProblem_OutageAssumedWhileGridDown(t *testing.T) {
	snap := plannerTestSnapshot()
	snap.gridUp = false
	now := time.Date(2026, 12, 14, 13, 0, 0, 0, time.Local)
	pr := buildPlannerProblem(snap, newLoadProfile(), now)

	assert.True(t, pr.horizon[0].GridDown)
	assert.True(t, pr.horizon[35].GridDown, "inside the assumed 6h")
	assert.False(t, pr.horizon[36].GridDown, "assumed back after 6h")
}

func TestActionLabel(t *testing.T) {
	assert.Equal(t, "Idle", actionLabel(planner.Action{Mode: planner.Fixed}))
	assert.Equal(t, "Charge 2000W +car", actionLabel(planner.Action{Mode: planner.Fixed, SetW: 2000, Car: true}))
	assert.Equal(t, "Discharge 1500W miner Eco",
		actionLabel(planner.Action{Mode: planner.Fixed, SetW: -1500, Miner: planner.MinerEco}))
	assert.Equal(t, "Match / charge 3500W", actionLabel(planner.Action{Mode: planner.Match, AbsorbW: 3500}))
	assert.Equal(t, "Half", actionLabel(planner.Action{Mode: planner.Half}))
}

func TestPlanReason_ExplainsAgainstIdle(t *testing.T) {
	plan := planner.Plan{
		Chosen: planner.Breakdown{Action: planner.Action{Mode: planner.Match}, Future: 0.17},
		Idle:   planner.Breakdown{Action: planner.Action{Mode: planner.Fixed}, Import: 0.31},
	}
	assert.Equal(t, "Match: $0.14 better than Idle (import +0.31, later -0.17)", planReason(plan, 0.05))

	plan.Chosen = plan.Idle
	assert.Equal(t, "Idle (no better than Idle this slot)", planReason(plan, 0.05))
}

func TestPlanReason_SaysPlainlyWhenHolding(t *testing.T) {
	charge := planner.Action{Mode: planner.Fixed, SetW: 1000, Miner: planner.MinerStandard}
	idle := planner.Action{Mode: planner.Fixed, Miner: planner.MinerStandard}
	plan := planner.Plan{
		Held:   true,
		Chosen: planner.Breakdown{Action: idle, Future: 0.03},
		Better: planner.Breakdown{Action: charge},
	}
	assert.Equal(t, "Idle miner Standard (holding: Charge 1000W miner Standard would be only $0.03 better, under the $0.05 margin)",
		planReason(plan, 0.05))
}

func TestMinerReason(t *testing.T) {
	at := time.Date(2026, 12, 12, 21, 0, 0, 0, time.Local)
	plan := planner.Plan{Miner: &planner.MinerChoice{
		Start:  at,
		Chosen: planner.Breakdown{Action: planner.Action{Miner: planner.MinerStandard}, Mining: -1.50, Export: -0.40},
		Alt:    planner.Breakdown{Action: planner.Action{Miner: planner.MinerEco}, Mining: -0.30, Export: -0.75, Future: -0.05},
	}}
	assert.Equal(t, "Sat 21:00 Standard: $0.80 better than Eco over the plan (mining +1.20, export -0.35, stored -0.05)",
		minerReason(plan, 0.5))

	plan.Miner.Chosen, plan.Miner.Alt = planner.Breakdown{Action: planner.Action{Miner: planner.MinerOff}},
		planner.Breakdown{Action: planner.Action{Miner: planner.MinerEco}, Mining: -0.30}
	assert.Equal(t, "Sat 21:00 Off: Eco would be only $0.30 better, under the $0.50 hurdle", minerReason(plan, 0.5))

	assert.Equal(t, "No miner decision in the plan", minerReason(planner.Plan{}, 0.5))
}

func TestBuildPlannerProblem_LoadBlendsFromNowToHistory(t *testing.T) {
	snap := plannerTestSnapshot()
	snap.loadNowW = 2500 // AC running; history (empty profile) says 1000W
	now := time.Date(2026, 12, 14, 22, 0, 0, 0, time.Local)
	pr := buildPlannerProblem(snap, newLoadProfile(), now)

	assert.InDelta(t, 2500, pr.horizon[0].BaseLoadW, 1e-6)
	assert.InDelta(t, 1750, pr.horizon[9].BaseLoadW, 1e-6, "halfway through the 3h blend")
	assert.InDelta(t, 1000, pr.horizon[18].BaseLoadW, 1e-6, "back on history after 3h")
	assert.InDelta(t, 1000, pr.horizon[30].BaseLoadW, 1e-6)

	snap.settings["load_blend_hours"] = 0
	pr = buildPlannerProblem(snap, newLoadProfile(), now)
	assert.InDelta(t, 1000, pr.horizon[0].BaseLoadW, 1e-6, "0 uses history alone")
}

func TestReplanTrigger_PlansOnCadenceAndOnAnySettingChange(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 13, 2, 0, 0, time.Local)
	base := map[string]float64{"car_value": 0.30}
	var r replanTrigger
	assert.True(t, r.due(t0, base), "first plan straight away")
	r.planned(base, t0)
	assert.False(t, r.due(t0.Add(time.Minute), base), "nothing changed: wait for 13:10")
	assert.True(t, r.due(time.Date(2026, 12, 14, 13, 10, 0, 0, time.Local), base))
	assert.True(t, r.due(t0.Add(time.Second), map[string]float64{"car_value": 0.35}), "a change plans at once")
}

func TestEchoPlannerCommands_EchoesEachNewCommandOnce(t *testing.T) {
	out := make(chan MQTTMessage, 10)
	sender := NewMQTTSender(out)
	st := plannerSettings[0]
	data := makeDisplayData(nil, nil, map[string]string{st.commandTopic(): plannerCommandUnset})
	last := map[string]float64{}

	echoPlannerCommands(data, last, sender)
	assert.Empty(t, out, "the startup seed is not a command")

	data.TopicData[st.commandTopic()] = &FloatTopicData{Current: 0.42}
	echoPlannerCommands(data, last, sender)
	echoPlannerCommands(data, last, sender)
	require.Len(t, out, 1, "echoed once")
	msg := <-out
	assert.Equal(t, st.stateTopic(), msg.Topic)
	assert.Equal(t, "0.42", string(msg.Payload))

	data.TopicData[st.commandTopic()] = &FloatTopicData{Current: 99}
	echoPlannerCommands(data, last, sender)
	assert.Equal(t, formatSetting(st.max), string((<-out).Payload), "clamped to the setting's range")
}

func TestStorageNeed_CountsTheMorningOfASunnyDay(t *testing.T) {
	start := time.Date(2026, 12, 16, 6, 0, 0, 0, time.Local)
	var slots []planner.Slot
	for i := range 144 {
		x := planner.Slot{BaseLoadW: 1000}
		if hour := start.Add(time.Duration(i) * plannerSlot).Hour(); hour >= 9 && hour < 17 {
			x.Solar2W = 6000 // 8h × 5kW surplus: the day nets far positive
		}
		slots = append(slots, x)
	}
	// 06:00–09:00 runs 3kWh down before the sun covers it; the day then refills
	// far more than the 13h of evening and night need.
	assert.InDelta(t, 3000, storageNeed(slots), 1e-6)

	for i := range slots {
		slots[i].Solar2W /= 6 // overcast: 1kW, never ahead of the load
	}
	assert.InDelta(t, 16000, storageNeed(slots), 1e-6, "the whole day but its 8 covered hours")
}

func TestDayAfter_UsesSolcastDay3(t *testing.T) {
	end := time.Date(2026, 12, 16, 6, 0, 0, 0, time.Local)
	noon := time.Date(2026, 12, 16, 12, 0, 0, 0, time.Local)
	day3 := governor.ForecastPeriods{
		{PeriodStart: noon, PvEstimate: 1},
		{PeriodStart: noon.Add(30 * time.Minute), PvEstimate: 0},
	}
	flat := func(time.Time) float64 { return 800 }
	slots := dayAfter(day3, nil, end, flat)
	require.Len(t, slots, 144)
	assert.InDelta(t, 1000*solarMultiplier2, slots[36].Solar2W, 1e-6, "12:00")
	assert.Zero(t, slots[0].Solar2W, "06:00")
	assert.InDelta(t, 800, slots[0].BaseLoadW, 1e-6)

	h := []planner.PlanSlot{{Start: end.Add(-time.Hour), Slot: planner.Slot{BaseLoadW: 123}}}
	assert.Equal(t, []planner.Slot{h[0].Slot}, dayAfter(nil, h, end, flat), "no day 3: the last 24h stand in")
}
