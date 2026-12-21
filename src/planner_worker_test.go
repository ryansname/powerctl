package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func TestBuildPlannerProblem_HorizonRunsTo6amThreeDaysOn(t *testing.T) {
	now := time.Date(2026, 12, 14, 13, 7, 0, 0, time.Local)
	pr := buildPlannerProblem(plannerTestSnapshot(), newLoadProfile(), now)

	assert.Equal(t, time.Date(2026, 12, 14, 13, 0, 0, 0, time.Local), pr.horizon[0].Start)
	last := pr.horizon[len(pr.horizon)-1]
	assert.Equal(t, time.Date(2026, 12, 17, 5, 0, 0, 0, time.Local), last.Start)
	assert.InDelta(t, 1, last.Hours, 1e-9, "the far end is in hours")
	assert.InDelta(t, 0.2*75000, pr.state.CarShortWh, 1e-6)
	assert.InDelta(t, 21750, pr.state.B3Wh, 1e-6)
}

func TestCoarsenHorizon_TiersLineUpAndConserveEnergy(t *testing.T) {
	start := time.Date(2026, 12, 14, 13, 10, 0, 0, time.Local)
	fine := make([]planner.PlanSlot, 6*30) // 30 hours
	for i := range fine {
		fine[i].Start = start.Add(time.Duration(i) * plannerSlot)
		fine[i].Solar2W = float64(i)
		fine[i].ImportPrice = ImportPrice(fine[i].Start)
	}
	fine[45].MinerDecision = true // 20:40: can't sit inside a merged slot

	h := coarsenHorizon(fine)
	var fineWh, coarseWh float64
	for _, x := range fine {
		fineWh += x.Solar2W * plannerSlot.Hours()
	}
	for i, x := range h {
		hours := x.Hours
		if hours == 0 {
			hours = plannerSlot.Hours()
		}
		coarseWh += x.Solar2W * hours
		slot := time.Duration(hours * float64(time.Hour))
		assert.True(t, x.Start.Truncate(slot).Equal(x.Start), "slot %d at %v starts on its length", i, x.Start)
		if i > 0 {
			prev := h[i-1]
			assert.True(t, x.Start.Sub(prev.Start) > 0)
		}
		if x.Start.Sub(start) < 6*time.Hour {
			assert.Zero(t, x.Hours, "the first 6 hours stay at 10 min")
		}
	}
	assert.InDelta(t, fineWh, coarseWh, 1e-6)
	assert.Less(t, len(h), len(fine)/2)

	at := func(hh, mm int) planner.PlanSlot {
		for _, x := range h {
			if x.Start.Equal(time.Date(2026, 12, 14, hh, mm, 0, 0, time.Local)) {
				return x
			}
		}
		t.Fatalf("no slot at %02d:%02d", hh, mm)
		return planner.PlanSlot{}
	}
	assert.Zero(t, at(19, 10).Hours, "19:10 waits for 19:30 to line up")
	assert.InDelta(t, 0.5, at(19, 30).Hours, 1e-9)
	assert.Zero(t, at(20, 30).Hours, "20:30-21:00 holds the 20:40 decision, so it stays fine")
	assert.True(t, at(20, 40).MinerDecision)
	assert.InDelta(t, 0.5, at(21, 0).Hours, 1e-9)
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
	assert.Equal(t, []string{"14 09:00", "14 21:00", "15 09:00", "15 21:00", "16 09:00", "16 21:00"}, decisions)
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
	assert.Equal(t, "Charge 2000W +car 8A", actionLabel(planner.Action{Mode: planner.Fixed, SetW: 2000, Car: planner.Car8A}))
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
	assert.Equal(t, "Match: $0.14 better than Idle (Idle would save $0.17 later but import $0.31 more)", planReason(plan, 0.05))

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
	assert.Equal(t, "Sat 21:00 Standard: $0.80 better than Eco over the plan (Eco would sell $0.35 more and leave $0.05 more stored but earn $1.20 less mining)",
		minerReason(plan, 0.5))

	// The screenshot case: Off over Eco at Sunday's morning decision.
	plan.Miner.Start = time.Date(2026, 12, 13, 9, 0, 0, 0, time.Local)
	plan.Miner.Chosen = planner.Breakdown{Action: planner.Action{Miner: planner.MinerOff}, Export: -2.00, PWWear: 0.20}
	plan.Miner.Alt = planner.Breakdown{Action: planner.Action{Miner: planner.MinerEco}, Export: -0.60, Mining: -0.92, PWWear: 0.07}
	assert.Equal(t, "Sun 09:00 Off: $0.35 better than Eco over the plan (Eco would earn $0.92 mining and save $0.13 PW2 wear but lose $1.40 of export)",
		minerReason(plan, 0.5))

	plan.Miner.Chosen, plan.Miner.Alt = planner.Breakdown{Action: planner.Action{Miner: planner.MinerOff}},
		planner.Breakdown{Action: planner.Action{Miner: planner.MinerEco}, Mining: -0.30}
	assert.Equal(t, "Sun 09:00 Off: Eco would be only $0.30 better, under the $0.50 hurdle", minerReason(plan, 0.5))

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
	base := plannerSnapshot{settings: map[string]float64{"car_value": 0.30}, gridUp: true}
	var r replanTrigger
	assert.True(t, r.due(t0, base), "first plan straight away")
	r.planned(base, t0)
	assert.False(t, r.due(t0.Add(time.Minute), base), "nothing changed: wait for 13:10")
	assert.True(t, r.due(time.Date(2026, 12, 14, 13, 10, 0, 0, time.Local), base))
	changed := base
	changed.settings = map[string]float64{"car_value": 0.35}
	assert.True(t, r.due(t0.Add(time.Second), changed), "a change plans at once")
}

func TestReplanTrigger_PlansAtOnceWhenTheGridChanges(t *testing.T) {
	t0 := time.Date(2026, 12, 21, 10, 47, 0, 0, time.Local)
	up := plannerSnapshot{settings: map[string]float64{}, gridUp: true}
	var r replanTrigger
	r.planned(up, t0)
	down := up
	down.gridUp = false
	assert.True(t, r.due(t0.Add(time.Second), down), "grid lost")
	r.planned(down, t0.Add(time.Second))
	assert.True(t, r.due(t0.Add(2*time.Second), up), "grid back")
	cuts := up
	cuts.expectingCuts = true
	assert.True(t, r.due(t0.Add(2*time.Second), cuts), "expecting cuts")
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

	data.TopicData[st.commandTopic()] = &FloatTopicData{Current: st.max + 1}
	echoPlannerCommands(data, last, sender)
	assert.Equal(t, formatSetting(st.max), string((<-out).Payload), "clamped to the setting's range")
}

func TestPeakVote(t *testing.T) {
	peak := time.Date(2026, 12, 14, 17, 30, 0, 0, time.Local) // a Monday
	forcing := newPlannerAction(planner.Action{Mode: planner.Match, PWForce: true}, peak.Add(-5*time.Minute))
	var force peakForce

	want, _ := peakVote(peak, false, forcing, 13000, 3000, &force)
	assert.Equal(t, VoteNoOpinion, want, "planner inactive")

	want, _ = peakVote(peak, true, forcing, 13000, 3000, &force)
	assert.Equal(t, VoteOn, want)
	assert.Equal(t, peakForce{window: peak.Add(-30 * time.Minute), startWh: 13000}, force, "remembers where PW2 began")

	want, _ = peakVote(peak.Add(10*time.Minute), true, forcing, 7600, 3000, &force)
	assert.Equal(t, VoteOn, want, "5.4kWh given")
	want, reason := peakVote(peak.Add(10*time.Minute), true, forcing, 7500, 3000, &force)
	assert.Equal(t, VoteNoOpinion, want, reason)
	assert.Equal(t, "peak budget spent", reason)
	want, _ = peakVote(peak.Add(15*time.Minute), true, forcing, 7700, 3000, &force)
	assert.Equal(t, VoteNoOpinion, want, "stays spent as PW2 soaks export back over the floor")
	want, _ = peakVote(peak.Add(24*time.Hour), true,
		newPlannerAction(planner.Action{Mode: planner.Match, PWForce: true}, peak.Add(24*time.Hour-5*time.Minute)),
		7700, 3000, &force)
	assert.Equal(t, VoteOn, want, "the next peak starts afresh")

	want, _ = peakVote(peak.Add(-time.Hour), true, forcing, 13000, 3000, &force)
	assert.Equal(t, VoteNoOpinion, want, "not a peak")
	want, _ = peakVote(peak.Add(time.Hour), true, forcing, 13000, 3000, &force)
	assert.Equal(t, VoteNoOpinion, want, "stale plan")
}

func TestPlannerProblem_PeakWindowsAndFloors(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.Local) // a Monday
	snap := plannerTestSnapshot()
	snap.pwSOC = 100
	pr := buildPlannerProblem(snap, newLoadProfile(), now)
	for _, x := range pr.horizon {
		lt := x.Start.Local()
		inPeak := lt.Weekday() != time.Saturday && lt.Weekday() != time.Sunday &&
			(lt.Hour() >= 7 && lt.Hour() < 11 || lt.Hour() >= 17 && lt.Hour() < 21)
		assert.Equal(t, inPeak, x.PWPeak, lt)
		if inPeak {
			assert.InDelta(t, 13500-plannerPeakBudgetWh, x.PWForceFloorWh, 1, "no history: from now")
		}
	}

	// Once forcing, the floor comes from where PW2 began.
	snap.forced = peakForce{window: time.Date(2026, 12, 14, 17, 0, 0, 0, time.Local), startWh: 12000}
	pr = buildPlannerProblem(snap, newLoadProfile(), now)
	for _, x := range pr.horizon {
		if x.PWPeak && peakStart(x.Start).Equal(snap.forced.window) {
			assert.InDelta(t, 12000-plannerPeakBudgetWh, x.PWForceFloorWh, 1)
		}
	}
}

func TestPeakFloor_FromWherePW2StartsForcing(t *testing.T) {
	w := time.Date(2026, 12, 14, 17, 0, 0, 0, time.Local)
	snap := plannerTestSnapshot()
	assert.InDelta(t, 9000-plannerPeakBudgetWh, snap.peakFloor(w, 9000), 1e-6, "no history: from now")

	for i := range 24 {
		snap.prevSteps = append(snap.prevSteps, planner.PlanStep{
			Start:  w.Add(time.Duration(i-6) * plannerSlot),
			State:  planner.State{PWWh: 13000 - float64(i)*100},
			Action: planner.Action{PWForce: i >= 15},
		})
	}
	assert.InDelta(t, 13000-1500-plannerPeakBudgetWh, snap.peakFloor(w, 9000), 1e-6, "where the plan starts forcing")

	for i := range snap.prevSteps {
		snap.prevSteps[i].Action.PWForce = false
	}
	assert.InDelta(t, 13000-600-plannerPeakBudgetWh, snap.peakFloor(w, 9000), 1e-6, "else the window's start")

	snap.forced = peakForce{window: w, startWh: 12000}
	assert.InDelta(t, 12000-plannerPeakBudgetWh, snap.peakFloor(w, 9000), 1e-6, "once started, where it began")
}

// The planner's worst case (BenchmarkSolve78h) on the coarsened horizon it
// actually solves.
func BenchmarkSolveCoarse78h(b *testing.B) {
	p := planner.DefaultParams(plannerSlot.Hours())
	start := time.Date(2026, 12, 14, 0, 10, 0, 0, time.Local) // Monday
	fine := make([]planner.PlanSlot, 468)
	for i := range fine {
		x := &fine[i]
		x.Start = start.Add(time.Duration(i) * plannerSlot)
		hour := x.Start.Hour()
		x.ImportPrice, x.ExportPrice, x.MiningPrice = 0.30, 0.10, 0.05
		x.BaseLoadW = 1000
		if hour >= 7 && hour < 19 {
			x.Solar1W, x.Solar2W, x.Solar34W = 3000, 3000, 4000
		}
		x.CarPluggedIn = true
		x.MinerDecision = hour%12 == 9 && x.Start.Minute() == 0
		x.PWPeak = hour >= 7 && hour < 11 || hour >= 17 && hour < 21
	}
	h := coarsenHorizon(fine)
	s0 := planner.State{B3Wh: p.B3CapacityWh / 2, PWWh: p.PWCapacityWh / 2, CarShortWh: 20000}
	w := planner.Weights{CarGrid: 0.24, CarSolarHi: 0.19, CarSolarLo: 0.15, CarSpare: 0.13, PWWear: 0.05, Unserved: 1, StorageValue: 0.14, MinerTransition: 0.1, HoldMargin: 0.02}
	b.ReportMetric(float64(len(h)), "slots")
	for b.Loop() {
		planner.Solve(p, w, planner.DefaultGrid, h, s0, planner.MinerOff, nil)
	}
}
