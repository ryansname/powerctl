package main

import (
	"fmt"
	"time"

	"github.com/ryansname/powerctl/src/planner"
)

const (
	// TopicPlannerAction carries the planner's first-slot action for the fast
	// layer, as a plannerAction. Not retained: a restart replans within a reading.
	TopicPlannerAction = "powerctl/planner/action"

	// TopicPlannerActiveState is the powerctl_planner_active switch: on, a fresh
	// plan drives B3; off (or stale), the rule-based strategy does.
	TopicPlannerActiveState = "homeassistant/switch/powerctl_planner_active/state"

	// plannerStaleAfter is how old a plan may be before the fast layer stops
	// trusting it: two replanning intervals, so one late or failed solve is
	// carried by the last plan.
	plannerStaleAfter = 2 * plannerInterval
)

// plannerAction is the planner's choice for the current slot, as the fast layer
// reads it. Car and Miner are published for display; only the Multiplus part is
// acted on so far.
type plannerAction struct {
	Mode      string    `json:"mode"` // planner.Mode name: Fixed, Half or Match
	SetW      float64   `json:"set_w"`
	AbsorbW   float64   `json:"absorb_w"`
	Car       bool      `json:"car"`
	Miner     string    `json:"miner"`
	Label     string    `json:"label"`
	PlannedAt time.Time `json:"planned_at"`
}

func newPlannerAction(a planner.Action, plannedAt time.Time) plannerAction {
	return plannerAction{
		Mode:      a.Mode.String(),
		SetW:      a.SetW,
		AbsorbW:   a.AbsorbW,
		Car:       a.Car,
		Miner:     a.Miner.String(),
		Label:     actionLabel(a),
		PlannedAt: plannedAt,
	}
}

// fresh returns the action if it is recent enough to act on and names a mode
// the fast layer knows.
func (a plannerAction) fresh(now time.Time) (plannerAction, bool) {
	if a.PlannedAt.IsZero() || now.Sub(a.PlannedAt) > plannerStaleAfter || now.Before(a.PlannedAt.Add(-time.Minute)) {
		return a, false
	}
	switch a.Mode {
	case planner.Fixed.String(), planner.Half.String(), planner.Match.String():
		return a, true
	}
	return a, false
}

// planIntent turns the planner's action into the Multiplus target, against the
// same gap the rule-based strategy supplies: the 1-min max of house load less
// the generation feeding it, so a spiky load doesn't drain PW2.
//   - Fixed: hold SetW. A charge takes only the surplus, so never at PW2's or
//     the grid's expense; a discharge above the gap fills PW2, then exports.
//   - Half / Match: when short, cover half or all of the gap; with a surplus,
//     charge up to AbsorbW (0 leaves it to PW2).
//
// The safeties bound the result like any other strategy.
func planIntent(plan plannerAction, input DynamicInput, state *DynamicInverterState) strategyIntent {
	gap := state.houseLoadMax.Max() - (input.Solar1Power + input.Solar2Power + input.Inverter1to9Power)

	var target float64
	switch plan.Mode {
	case planner.Fixed.String():
		target = plan.SetW
		if target > 0 {
			target = min(target, max(0, -gap))
		}
	default: // Half, Match
		switch {
		case gap <= 0:
			target = min(plan.AbsorbW, -gap)
		case plan.Mode == planner.Half.String():
			target = -gap / 2
		default:
			target = -gap
		}
	}

	carStatus := ""
	if input.CarChargingEnabled {
		carStatus = "planner" // the car is load in the gap, not an override
	}
	return strategyIntent{
		c:          DynamicModeConstraint{Target: target, MaxDischarge: dynamicMaxDischargeW, MaxCharge: dynamicMaxChargeW},
		priority:   fmt.Sprintf("Plan: %s", plan.Label),
		carStatus:  carStatus,
		chargeCapW: dynamicMaxChargeW,
	}
}
