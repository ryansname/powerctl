package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/ryansname/powerctl/src/planner"
	"github.com/stretchr/testify/assert"
)

var carT0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.Local)

func carPlan(mode planner.CarMode) plannerAction {
	return newPlannerAction(planner.Action{Mode: planner.Match, Car: mode}, carT0)
}

func carHome() carInput {
	return carInput{enabled: true, plannerActive: true, home: true, plugged: true, amps: 16}
}

func services(cmds []carCommand) []string {
	out := make([]string, len(cmds))
	for i, c := range cmds {
		out[i] = c.String()
	}
	return out
}

func TestCarControl_StopsAnAutoStartThenRestsAt16A(t *testing.T) {
	var c carControl
	in := carHome()
	in.switchOn = true // plugged in and the car started itself
	cmds, _ := c.step(carT0, carPlan(planner.CarOff), in)
	assert.Equal(t, []string{"switch.turn_off"}, services(cmds))

	in.switchOn, in.amps = false, 8 // stopped, but left at 8A
	cmds, _ = c.step(carT0.Add(30*time.Second), carPlan(planner.CarOff), in)
	assert.Empty(t, cmds, "one command a minute")
	cmds, _ = c.step(carT0.Add(time.Minute), carPlan(planner.CarOff), in)
	assert.Equal(t, []string{"number.set_value 16"}, services(cmds))
}

func TestCarControl_FixedRates(t *testing.T) {
	var c carControl
	cmds, _ := c.step(carT0, carPlan(planner.Car8A), carHome())
	assert.Equal(t, []string{"number.set_value 8", "switch.turn_on"}, services(cmds))

	var d carControl
	cmds, _ = d.step(carT0, carPlan(planner.Car16A), carHome())
	assert.Equal(t, []string{"switch.turn_on"}, services(cmds))
}

func TestCarControl_LeavesTheCarAloneUnlessItsOurs(t *testing.T) {
	for name, mod := range map[string]func(*carInput){
		"switch off":  func(in *carInput) { in.enabled = false },
		"planner off": func(in *carInput) { in.plannerActive = false },
		"away":        func(in *carInput) { in.home = false },
		"unplugged":   func(in *carInput) { in.plugged = false },
	} {
		var c carControl
		in := carHome()
		in.switchOn = true
		mod(&in)
		cmds, _ := c.step(carT0, carPlan(planner.CarOff), in)
		assert.Empty(t, cmds, name)
	}
	var c carControl
	stale := carPlan(planner.CarOff)
	cmds, _ := c.step(carT0.Add(time.Hour), stale, carHome())
	assert.Empty(t, cmds, "stale plan")
}

func TestCarControl_ExcessFollowsTheSurplus(t *testing.T) {
	var c carControl
	in := carHome()
	in.sitePowerW = -2500 // exporting 2.5kW: 10A
	cmds, _ := c.step(carT0, carPlan(planner.CarExcess), in)
	assert.Equal(t, []string{"number.set_value 10", "switch.turn_on"}, services(cmds))

	in.switchOn, in.amps = true, 10
	in.sitePowerW = -300 // 1A more available: not worth a command
	at := carT0.Add(time.Minute)
	cmds, _ = c.step(at, carPlan(planner.CarExcess), in)
	assert.Empty(t, cmds)
	in.sitePowerW = 200 // importing: down at once
	cmds, _ = c.step(at, carPlan(planner.CarExcess), in)
	assert.Equal(t, []string{"number.set_value 9"}, services(cmds))
}

func TestCarControl_ExcessRidesACloudThenStops(t *testing.T) {
	var c carControl
	in := carHome()
	in.switchOn, in.amps = true, 6
	in.sitePowerW = 1000 // a cloud: only 1.8kW−1kW for the car
	cmds, _ := c.step(carT0, carPlan(planner.CarExcess), in)
	assert.Empty(t, cmds, "holds the minimum")
	replanned := newPlannerAction(planner.Action{Car: planner.CarExcess}, carT0.Add(15*time.Minute))
	cmds, _ = c.step(carT0.Add(19*time.Minute), replanned, in)
	assert.Empty(t, cmds)
	cmds, _ = c.step(carT0.Add(20*time.Minute), replanned, in)
	assert.Equal(t, []string{"switch.turn_off"}, services(cmds))

	var d carControl
	in.switchOn = false
	cmds, _ = d.step(carT0, carPlan(planner.CarExcess), in)
	assert.Equal(t, []string{"number.set_value 16"}, services(cmds), "too little to start: stays off, at rest")
}

func TestCarControl_WakesThenBacksOffWhenCommandsDontTake(t *testing.T) {
	var c carControl
	in := carHome()
	at := carT0
	var sent []string
	for range 6 * 60 { // the car never responds
		plan := newPlannerAction(planner.Action{Car: planner.Car16A}, at)
		if cmds, _ := c.step(at, plan, in); len(cmds) > 0 {
			sent = append(sent, fmt.Sprintf("%v %v", at.Sub(carT0), services(cmds)))
		}
		at = at.Add(time.Minute)
	}
	assert.Equal(t, []string{
		"0s [switch.turn_on]",
		"1m0s [button.press]", // no response: wake it
		"2m0s [switch.turn_on]",
		"4m0s [switch.turn_on]", // then back off, doubling
		"8m0s [switch.turn_on]",
		"16m0s [switch.turn_on]",
		"32m0s [switch.turn_on]",
		"48m0s [switch.turn_on]",
	}, sent[:8])

	in.switchOn = true // it finally took
	cmds, _ := c.step(at, newPlannerAction(planner.Action{Car: planner.Car16A}, at), in)
	assert.Empty(t, cmds)
	cmds, _ = c.step(at, newPlannerAction(planner.Action{Car: planner.CarOff}, at), in)
	assert.Equal(t, []string{"switch.turn_off"}, services(cmds), "caught up: back to a minute")
}
