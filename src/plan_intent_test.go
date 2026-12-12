package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/ryansname/powerctl/src/planner"
)

// planned returns the base input (1kW house, no generation) with the planner
// active and a just-made plan for a.
func planned(a planner.Action) DynamicInput {
	input := makeBaseDynamicInput()
	input.PlannerActive = true
	input.Plan = newPlannerAction(a, time.Now())
	return input
}

func TestPlanIntent_DrivesTheSetpointWhenActiveAndFresh(t *testing.T) {
	cases := []struct {
		name   string
		action planner.Action
		solar1 float64
		want   float64
	}{
		{"match covers the gap", planner.Action{Mode: planner.Match}, 0, -1000},
		{"half covers half", planner.Action{Mode: planner.Half}, 0, -500},
		{"fixed discharge holds its level", planner.Action{Mode: planner.Fixed, SetW: -2000}, 0, -2000},
		{"idle", planner.Action{Mode: planner.Fixed}, 0, 0},
		{"fixed charge takes the surplus", planner.Action{Mode: planner.Fixed, SetW: 3500}, 3000, 2000},
		{"fixed charge never draws on PW2", planner.Action{Mode: planner.Fixed, SetW: 3500}, 500, 0},
		{"match leaves a surplus to PW2", planner.Action{Mode: planner.Match}, 3000, 0},
		{"match absorbs up to its level", planner.Action{Mode: planner.Match, AbsorbW: 1500}, 3000, 1500},
		{"half absorbs the lot", planner.Action{Mode: planner.Half, AbsorbW: 3500}, 3000, 2000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			input := planned(c.action)
			input.Solar1Power = c.solar1
			setpoint, debug := calculateDynamicSetpoint(input, makeTestDynamicState(), noVoltLimit)
			assert.InDelta(t, c.want, setpoint, 1e-6)
			assert.Equal(t, "Plan: "+actionLabel(c.action), debug.Priority)
		})
	}
}

func TestPlanIntent_SafetiesStillBind(t *testing.T) {
	input := planned(planner.Action{Mode: planner.Fixed, SetW: -3500})
	input.Solar1Power = 3000 // 1.5kW of cable headroom
	setpoint, _ := calculateDynamicSetpoint(input, makeTestDynamicState(), noVoltLimit)
	assert.InDelta(t, -1500, setpoint, 1e-6, "transfer limit")

	input = planned(planner.Action{Mode: planner.Match})
	setpoint, _ = calculateDynamicSetpoint(input, makeTestDynamicState(), noDischarge)
	assert.Zero(t, setpoint, "a discharge cap binds the plan too")
}

func TestPlanIntent_FallsBackToTheRulesWhenStaleOrOff(t *testing.T) {
	rules, ruleDebug := calculateDynamicSetpoint(makeBaseDynamicInput(), makeTestDynamicState(), noVoltLimit)

	stale := planned(planner.Action{Mode: planner.Fixed, SetW: -3000})
	stale.Plan.PlannedAt = time.Now().Add(-plannerStaleAfter - time.Minute)
	setpoint, debug := calculateDynamicSetpoint(stale, makeTestDynamicState(), noVoltLimit)
	assert.InDelta(t, rules, setpoint, 1e-6)
	assert.Equal(t, "Plan stale: "+ruleDebug.Priority, debug.Priority)

	off := planned(planner.Action{Mode: planner.Fixed, SetW: -3000})
	off.PlannerActive = false
	setpoint, debug = calculateDynamicSetpoint(off, makeTestDynamicState(), noVoltLimit)
	assert.InDelta(t, rules, setpoint, 1e-6, "shadow: a fresh plan is ignored")
	assert.Equal(t, ruleDebug.Priority, debug.Priority)
}

func TestPlannerAction_Fresh(t *testing.T) {
	now := time.Now()
	a := newPlannerAction(planner.Action{Mode: planner.Match}, now)
	_, ok := a.fresh(now.Add(plannerStaleAfter - time.Second))
	assert.True(t, ok)
	_, ok = a.fresh(now.Add(plannerStaleAfter + time.Second))
	assert.False(t, ok, "too old")
	_, ok = (plannerAction{}).fresh(now)
	assert.False(t, ok, "never planned")
	a.Mode = planner.Exact
	_, ok = a.fresh(now)
	assert.False(t, ok, "not a mode the fast layer acts on")
}
