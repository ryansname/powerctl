package main

import (
	"fmt"
	"time"

	"github.com/ryansname/powerctl/src/planner"
)

const (
	// TopicCarControlState is the powerctl_car_control switch: on, the planner
	// starts, stops and sets the amps of the car's charging while it's active.
	TopicCarControlState = "homeassistant/switch/powerctl_car_control/state"

	topicCarLocation = "homeassistant/device_tracker/plb942_fleet_location/state"
	// Tesla Fleet: the old Owner API's commands are refused.
	topicCarChargerSwitch = "homeassistant/switch/plb942_fleet_charge/state"
	topicCarChargingAmps  = "homeassistant/number/plb942_fleet_charge_current/state"

	entityCarChargerSwitch = "switch.plb942_fleet_charge"
	entityCarChargingAmps  = "number.plb942_fleet_charge_current"
	entityCarWakeUp        = "button.plb942_fleet_wake"

	// carRestAmps is where the amps are left whenever charging stops, so a
	// charge started by hand (or by the car on plug-in) runs at full rate.
	carRestAmps = 16.0
	// carCommandGap spaces commands to the car: its state comes back by
	// polling (~1 min), so sooner would act on what it hasn't reported yet.
	carCommandGap = time.Minute
	// carMaxGap caps the back-off: the same commands again mean the last ones
	// didn't take (the car unreachable, or the API refusing), so the gap
	// doubles each repeat up to this.
	carMaxGap = 16 * time.Minute
)

// CarControlTopics are the topics carControl reads.
func CarControlTopics() []string {
	return []string{TopicCarControlState, topicCarLocation, topicCarChargerSwitch, topicCarChargingAmps, topicCarAwake}
}

// carInput is what carControl reads each tick.
type carInput struct {
	enabled       bool // powerctl_car_control
	plannerActive bool
	home, plugged bool
	awake         bool    // HACK: see carChargerPowerW
	switchOn      bool    // the charge switch: charging, or asked to
	amps          float64 // the charge current setting
}

func extractCarInput(d DisplayData) carInput {
	return carInput{
		enabled:       d.GetBoolean(TopicCarControlState),
		plannerActive: d.GetBoolean(TopicPlannerActiveState),
		home:          d.GetString(topicCarLocation) == "home",
		plugged:       d.GetBoolean(topicCarPluggedIn),
		awake:         d.GetBoolean(topicCarAwake),
		switchOn:      d.GetBoolean(topicCarChargerSwitch),
		amps:          d.GetFloat(topicCarChargingAmps).Current,
	}
}

// carCommand is one service call to the car.
type carCommand struct {
	domain, service, entity string
	data                    map[string]any
}

func (c carCommand) String() string {
	if c.data != nil {
		return fmt.Sprintf("%s.%s %v", c.domain, c.service, c.data["value"])
	}
	return c.domain + "." + c.service
}

// carControl drives the car to the planner's slot-0 car mode.
type carControl struct {
	lastCommand time.Time
	lastSent    string        // the commands last sent, to spot a repeat
	gap         time.Duration // until the next command; doubles on a repeat
	woke        bool          // a wake-up has been sent for these commands
}

// carAmps is what the car should draw in mode: 0 for off.
func carAmps(mode planner.CarMode) float64 {
	switch mode {
	case planner.Car8A:
		return 8
	case planner.Car16A:
		return 16
	}
	return 0
}

// step returns the commands that move the car toward the plan, and why. It
// does nothing unless car control and the planner are on, the car is plugged
// in at home and the plan is fresh, so the car is otherwise left to the user.
func (c *carControl) step(now time.Time, plan plannerAction, in carInput) ([]carCommand, string) {
	a, ok := plan.fresh(now)
	switch {
	case !in.enabled || !in.plannerActive:
		return nil, "car control off"
	case !in.home || !in.plugged:
		return nil, "car not plugged in at home"
	case !ok:
		return nil, "no fresh plan"
	}
	target := carAmps(a.Car)
	why := "plan " + a.Car.String()
	if target == 0 && !in.awake {
		// HACK (see carChargerPowerW): asleep, it isn't charging whatever the
		// switch last read, and the rest amps can wait until it wakes, so
		// there's nothing worth waking it for.
		c.lastSent, c.woke, c.gap = "", false, carCommandGap
		return nil, "car asleep"
	}

	var cmds []carCommand
	setAmps := func(amps float64) {
		if in.amps != amps {
			cmds = append(cmds, carCommand{"number", "set_value", entityCarChargingAmps, map[string]any{"value": amps}})
		}
	}
	switch {
	case target == 0 && in.switchOn:
		cmds = append(cmds, carCommand{"switch", "turn_off", entityCarChargerSwitch, nil})
	case target == 0:
		setAmps(carRestAmps)
	default:
		setAmps(target)
		if !in.switchOn {
			cmds = append(cmds, carCommand{"switch", "turn_on", entityCarChargerSwitch, nil})
		}
	}
	switch {
	case len(cmds) == 0:
		c.lastSent, c.woke, c.gap = "", false, carCommandGap // the car caught up
	case now.Sub(c.lastCommand) < max(carCommandGap, c.gap):
		return nil, why
	default:
		sent := fmt.Sprint(cmds)
		switch {
		case sent != c.lastSent:
			c.gap, c.woke = carCommandGap, false
		case !c.woke:
			// They didn't take: the car may be asleep (its asleep sensor can't
			// be trusted). Wake it alone, and send them again once it's up.
			cmds, c.woke = []carCommand{{"button", "press", entityCarWakeUp, nil}}, true
		default:
			c.gap = min(carMaxGap, 2*max(carCommandGap, c.gap))
		}
		c.lastCommand, c.lastSent = now, sent
	}
	return cmds, why
}
