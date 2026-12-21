# CLAUDE.md

This file provides guidance to Claude Code when working with this repository.
You should use the home assistant integration to investigate and confirm names, options and behaviours; it is preferrable to automate and manage things within Powerctl.
When controlling devices in powerctl you can take two approaches:
1. Rely on internal state - this is good when the humans want to be able to override what is happening, but can be confusing #2 should be preferred unless there is good reason.
2. Rely on HA state via MQTT - this way there is not a desync between the HA view and powerctl view

Behavioural specs with tagged requirements live in `specs/` (e.g. `specs/discharge-arbiter.md`). When changing logic covered there, update the spec tag and the test that references it.

## Project Overview

`powerctl` is a Go-based MQTT client that monitors Home Assistant sensors and tracks battery state of charge. Connects to Home Assistant MQTT broker, subscribes to sensor topics, calculates real-time statistics, and monitors battery levels with automatic HA integration.

**Batteries:**
- Battery 2: 9.5 kWh (SunnyTech) - Solar 5 inflow, Inverters 1-9 outflow
- Battery 3: 3×14.5 kWh (Micromall) - Solar 3 & 4 inflow, Multiplus 2 48/5000/70 outflow

## Development Commands

```bash
nix-shell           # Enter dev environment
make build          # Build binary
make run            # Build and run with --force-enable --debug
make check          # Run linter, tests, verify vendorHash (ALWAYS run before commit)
make clean          # Remove binary
go test ./...       # Run tests
```

## Architecture

Goroutine-based with message passing via channels. All source code in `src/`.

### Core Components

1. **SafeGo** (src/main.go) - Launches goroutines with panic recovery; cancels app context on panic

2. **statsWorker** (src/stats.go) - Receives SensorMessage, maintains per-topic state, calculates percentiles only for topics in `requiredPercentiles` registry. 1-second ticker broadcasts DisplayData. Waits for all expected topics before sending. After 20s, initializes missing self-published topics.

3. **broadcastWorker** (src/broadcast_worker.go) - Actor pattern fan-out to downstream workers using non-blocking sends

4. **batteryCalibWorker** (src/battery_calib_worker.go) - Detects calibration events (Float Charging + voltage ≥ 53.6V + |net power| ≤ 250W), publishes reference points. Soft-caps SOC based on charge state when not in Float.

5. **batterySOCWorker** (src/battery_soc_worker.go) - Calculates SOC from calibration references with 10% conversion loss on outflows

6. **powerExcessCalculator** (src/power_excess_calculator.go) - Calculates excess power for dump loads based on battery levels and solar

7. **dumpLoadEnabler** (src/dump_load_enabler.go) - Controls miner workmode (Super/Standard/Eco/Sleep) based on excess power

8. **baselineInverterControl** (src/baseline_inverter_control.go) - Manages Battery 2 inverters (1-9) with multiple modes:
   - **Overflow**: Float Charging + SOC hysteresis (ON: 95.75%→99.5%, OFF: 98.5%→95%)
   - **Forecast Excess**: Targets 100% battery by solar end using `excess_wh / hours_until_solar_end`
   - **Baseline**: latched pair (2 inverters) — engages on B2 Float (so overflow hands straight over, no extra warmup) or 17:00–05:00; releases 05:00–17:00 once Solar 5 is Bulk Charging above 500W; holds otherwise (starts released on restart)
   - **Safety**: High frequency (Multiplus sensor, 5m max >52.75Hz) disables all. The Multiplus AC-in frequency is the only frequency input (on-change, ~1s; PW2 polls every 10s, the lounge AC 2–20s)
   - **Generation cap**: Overflow and Forecast Excess capped by a limit sliding from all inverters to the baseline pair (510W), floored to whole inverters: Multiplus frequency 5m max 50.5→52Hz, and (grid off only) Powerwall SOC 90→95%. While the grid is off the cap only ratchets down (inverters take >1min to start, so they mustn't cycle); with the grid up it follows the live value, so grid recovery lets both modes bounce back. Raw readings, no smoothing
   - **SOC limits**: Battery 2 hysteresis (ON: 15%→25%, OFF: 12.5%→22.5%)
   - **Low voltage**: Graduated hysteresis on 15m min voltage (ON: 52→53V, OFF: 50.75→52V)
   - **Limit**: 5000W - solar_1_power 15min P90 (skipped when Battery 3 SOC < 85%)
   - Selection: `max(overflow, forecast_excess, baseline)` then apply safety/SOC/voltage limits

9. **dynamicInverterControl** (src/dynamic_inverter_control.go) - Actively controls Multiplus II (Battery 3) setpoint every 5s. Range: -5000W to +3500W.
   - **Strategy vs safeties**: one strategy picks the target, then every safety below binds it. The strategy is `legacyIntent` (the rules: Priority 2/3, car override, Powerwall offset, B3 balance, forecast charge limit), or `planIntent` (src/plan_intent.go) when `powerctl_planner_active` is on and the planner's latest action (sent on a channel) is under 20 min old (else the rules, debug "Plan stale: …"). planIntent: Fixed holds a level (charge surplus-only), Half/Match cover ½/all of the gap (1-min house load max − generation) and absorb up to their level with a surplus
   - **Auto mode** (`powerctl_dynamic_auto` switch on): calculates setpoint, writes to HA entity for visibility
   - **Manual mode** (switch off): reads user-set HA number entity, passes through to Cerbo
   - **Priority 2 – Default Supply**: discharge to fill gap between house load max and total generation
   - **Priority 3 – Charge from Surplus**: charge from powerhouse-side excess
   - **4.5kW hard transfer limit**: `solar_1 + inverter_1_9 + multiplus_discharge ≤ 4500W`; forces charge when exceeded. Summed from the component meters so the Multiplus isn't in its own calculation; measured `powerhouse_net_power` is a failsafe into the voltage ceiling (>4600W sheds, ≥4500W blocks relaxing), for generation behind a dead meter. The export limit still strips the Multiplus from the site meter using its least-discharging power over 15s — a fresh reading against a stale total counts new discharge as headroom (runaway).
   - **Voltage ceiling**: discharge cap on the raw Multiplus AC-in reading (~1V steps). >253V sheds 50W/s from actual output; <251V relaxes 50W/s up to 3kW; holds between. Up to 3kW the Multiplus has free rein. Above 3kW the cap rises 120W/min while output is at it, up to 5kW, and is never more than 150W above actual output, so a drop can't jump straight back.
   - **CCL headroom**: keeps total battery current `CCL − 5A` in both directions via `headroomA = (CCL − 5) − (solar3A + solar4A)`, converted to watts `× voltage`. headroomA<0 (solar over the limit) forces Multiplus discharge of the excess to relieve MPPT throttling; headroomA>0 caps Multiplus MaxCharge at the remaining room so solar + charge stays under the limit. Stateless, no ramp; no-op at 0V. Frequency and transfer-limit constraints take precedence.
   - **Forecast charge limit**: caps voluntary charging at the rate needed for B3 to reach 115% by forecast solar-end — `deficit_wh / hours_until_solar_end`, where `deficit_wh = gap_to_115% − SolarMultiplier × remaining_solar_forecast`. The target is deliberately >100% as margin (at 98% B3 ended ~80%: the forecast solar didn't arrive); CCL/CVL stop charging when actually full. 0W once battery-side solar alone covers the gap; full once solar has ended. Uses the published remaining-solar forecast directly (it already declines through the day; a running min only risked latching an overnight zero). Transfer-limit forced absorption still applies at all SOC levels (MinCharge floor wins via lo>hi tie-break).
   - **B3 discharge limit**: max discharge tapered linearly from 0W at 10% B3 SOC to full at 20% (low-SOC protection, no hysteresis).
   - **Powerwall offset**: balances PW2 against B3 by adding a signed discharge offset to the intent, linear between PW SOC points 100%:−1kW, 95%:0, 40%:+250W, 20%:+500W, 5%:+5kW. Plain addition both ways (continuous across supply/charge); the house-side charge cap still bounds a negative offset. Zero while the PW SOC entity is unavailable (mqttWorker derives an internal availability flag; the SOC itself holds its last value).
   - **B3 balance**: maps B3 10–50% and PW 10–90% onto 0–1; while B3 is behind, subtracts 2kW × gap from the discharge offset so PW2 shares the draw instead of B3 emptying first. One-sided, and only trims discharge to 0 — never turns supply into charge (that would charge B3 from the B2 inverters while PW2 carries the house); zero when PW SOC unavailable.
   - **Car Charging** (`powerctl_car_charging` switch, auto mode only): overrides auto setpoint with max Multiplus discharge (clamped by the 4.5kW transfer and voltage limits) while gated on Battery 3 SOC ≥ `powerctl_car_charging_battery3_cutoff`, transfer headroom ≥ 1.5kW, and solar producing OR B3 above cutoff. Auto-disables when Battery 3 drops below cutoff or `sensor.plb942_fleet_charging` leaves `charging`.
   - **Frequency limit**: AS/NZS 4777.2-style: on crossing 50.25Hz the actual discharge is latched as Pref, then max discharge follows a line from Pref down to 0 at 53.5Hz (can recover along it, never past Pref). Pref drains 10W/s toward 0 while above the start, so B3 hands load back to the curtailed AC PV instead of settling partway down the line; below the start the cap holds at Pref, released after 60s (back above resumes the drain, no re-latch). Start is 50.25Hz off-grid (PW2 holds ~49.8Hz wanting charge, ~50Hz content; Primo derates from 50.25) but 51Hz grid-on, where Inv10's ~0.26Hz steps read a normal grid as 50.36Hz. Input is the Multiplus AC-in frequency (cycle-timed, ~0.26Hz lattice, dithers) through a 5s EMA; the limit drops immediately and relaxes at 10W/s (the Primo is slow to recover); below 49Hz (PW2 short of power) the hold is skipped and it relaxes at 100W/s. A raw reading ≥53.5Hz resets the EMA to it, so the line latches and cuts to 0 at once and recovers from the spike (PW2 at 100% gives only a short window before dropping the house). No grid-status or Powerwall SOC condition. Wins over car charging and CCL/CVL forced discharge (the MPPTs throttle instead)

10. **debugAggregatorWorker** (src/debug_aggregator_worker.go) - Receives `BaselineDebugInfo` and `DynamicDebugInfo`, renders a combined side-by-side GFM markdown table, publishes to `input_text.powerhouse_control_debug` on change only.

11. **mqttSenderWorker** (src/mqtt_sender.go) - Outgoing MQTT with 100-msg buffer, filters based on `powerctl_enabled` switch

11b. **healthWorker** (src/health_worker.go) - Owns liveness: marks the heartbeat on each DisplayData broadcast, which happens only once every expected topic has arrived and the loop is turning. Read back by `--healthcheck` (exec liveness probe); unmarked until the first broadcast, so a pod that never becomes ready CrashLoops instead of reporting healthy. Do **not** move this signal back onto MQTT publishes — cerboKeepaliveWorker publishes on its own timer with no DisplayData dependency and kept the probe green through a total outage.

12. **mqttInterceptorWorker** (src/mqtt_interceptor.go) - Filters inverter messages via `powerctl_inverter_enabled` switch

13. **mqttWorker** (src/mqtt_worker.go) - Connects to MQTT broker, subscribes to topics, forwards to statsWorker. Drops `unavailable` readings (statsWorker holds the last value), except inverters 1-9, whose power reads 0 and switch off so a dead inverter isn't counted as generation

14. **debugWorker** (src/debug_worker.go) - Interactive introspection via `--debug` flag. Commands: list, watch, unwatch, help

15. **sankeyWorker** (src/main.go) - Generates Sankey chart configs at startup via `src/sankey` package

16. **cerboKeepaliveWorker** (src/powerhouse3.go) - Sends Victron GX keepalive every 50s so Cerbo keeps publishing N/ topics. Also re-asserts `Hub4/DoNotFeedInOvervoltage=1` each tick: in ESS external control that flag is ours, and its feed-in default lets the Multiplus invert any overvoltage regardless of setpoint (tripped the fleet 2026-10-17)

17. **tankLevelsWorker** (src/tank_levels_worker.go) - Computes water tank fill % from 5m Tukey-trimean-smoothed ADC voltages + HA calibration input_numbers; publishes powerctl-owned sensors (Water Tanks device). Invalid data (sensor offline, degenerate calibration) ⇒ no publish ⇒ entities expire to unavailable. Spec: `specs/water-tanks.md`

18. **pumpControlWorker** (src/pump_control_worker.go) - Header tank pump control: daily start check during the 11:00 hour only (<75%, or <40% in flush mode = days 1-14 of Jan/Apr/Jul/Oct), <15% start floor any time, ≥90% stop any time. Starts `timer.pump_time_remaining` (3h) — HA automations own pump on/off. Spec: `specs/water-tanks.md`

19. **stateStoreWorker** (src/state_store.go) - Persists powerctl-owned control entities (the switches, PW2 discharge-mode select, car-charging cutoff number — `durableTopics`) to a TOML file (`<data-dir>/state.toml`) on change. It does **not** republish (a stale snapshot reverted live edits). The file is the cross-restart source of truth, **not** MQTT retention. On every MQTT (re)connect and on the HA birth message (`homeassistant/status`=online) the `announce` closure re-runs `announceDiscovery` (src/discovery.go) and restores state from the file — covering powerctl, broker, and HA restarts (the birth trigger closes the HA-only-restart gap since the broker is separate). Restore publishes are retain=false and bypass the enabled-gate + change-detection in mqttSenderWorker (`isControlStateTopic`). Discovery configs stay retained (entity definition); only state moved off retention. A one-time retained clear purges stale retained state (e.g. car_charging's old OFF).

20. **loungeACWorker** (src/lounge_ac_worker.go) - Makes lounge AC commands stick. One IR command is a multi-message Zigbee transfer to a sleepy end device (~80% completion) and SmartIR reports success regardless, so a miss desyncs HA from the unit and re-asking the same value is deduped upstream and sends nothing. A desired change starts a fixed schedule, each step timed from the change: +5s `homeassistant.update_entity` on the WiFi entity, +7s re-send to the IR entity (SmartIR re-transmits every service call), +12s refresh again, +14s command the WiFi entity directly (terminal). Actual is compared to desired before every step and a match ends the sequence, so a command that landed costs no second IR frame. Both entity changes and every outgoing command are logged. 0.5C tolerance bridges the IR/WiFi step mismatch; fractional setpoints floor when sent. Spec: `specs/lounge-ac.md`

21. **snapmakerCameraWorker** (src/snapmaker_camera_worker.go) - Keeps the Snapmaker U1 camera capturing while `sensor.snapmaker_u1_print_state` is `printing`: sends `camera.start_monitor` over Moonraker's websocket (HTTP JSON-RPC rejects it) every minute; stock firmware stops 6 min after the last call. Frames land at `/server/files/camera/monitor.jpg` (`/webcam/` is a dead stub). Host comes from the integration camera's `snapshot_url` attribute, so that entity must stay enabled. Live test: `-tags snapmaker_integration`

22. **plannerWorker** (src/planner_worker.go) - Strategy planner; shadow unless `powerctl_planner_active` is on (then its slot-0 action drives B3 via planIntent, it votes PW2 peak discharge, and with `powerctl_car_control` on it drives the car at home (src/car_control.go): via the Tesla Fleet entities (`plb942_fleet_*`; the old integration stopped updating 2026-12-18; car power is `sensor.plb942_fleet_charging_power`, a UI template helper on the Fleet device: volts × amps while charging; hack for Fleet not polling a sleeping car, so a finished charge's last reading stands: while `binary_sensor.plb942_fleet_status` is off, car power and `plb942_fleet_charging` read as 0/not charging, SOC reads as the limit if it was within 2% while still charging, and car control sends nothing while the plan is Off): Off stops it (also the car's own start on plug-in) and rests the amps at 16A, 8A/16A set the amps; commands only when the car differs from the plan, one a minute; commands that don't take get a `button.plb942_fleet_wake` alone, then repeats back off doubling to 16 min; miner not actuated). Every 10 min, and on the next reading after any setting, grid status or expecting-cuts change, builds a horizon to 06:00 three days on (Solcast today+tomorrow+day 3 × per-array multipliers, then day 3's night, so leftover storage is just valued at export, base-load profile percentile, B2 rule trajectory, Octopus prices via `ImportPrice`/`ExportPrice`, assumed outage while grid down or expecting cuts) and runs `planner.Solve` off-loop, with slots 10 min to 6h, 30 min to 24h, then 1h (published back at 10 min). Car is off/8A/16A (fixed: each change is a Fleet API command), with car-charging in the DP state so Car Stop Cost prices an early stop; the car's value is by SOC alone, in bands at two SOC settings priced off the tariff (night import+, export peak→base, under export→$0); Hold Margin steadies B3's level slot to slot. PW2 forced discharge may start in any weekday-peak slot and holds to the window's end or an outage (≤5.5kWh from where PW2 began, latched spent for the window; once spent PW2 soaks B3's export, so it starts late) and voted into the discharge arbiter as source "planner" while active. Weights/settings are numbers on their own Powerctl Planner device (durable in state.toml); they're non-optimistic and powerctl echoes their command topic to their state topic, because HA ignores `object_id` so the entity_id (and its statestream topic) follows the first registered name. Publishes `sensor.powerctl_planner_mode` (plan in attributes), `sensor.powerctl_planner_reason` (slot 0 vs Idle) and `sensor.powerctl_planner_miner_reason` (next miner decision vs the best other mode). Keeps a 28-day base-load profile (load − miner − car) in `<data-dir>/load_profile.json`. The pure simulation/solver is `src/planner/`; design in `docs/strategy-planner.md`

### Data Structures

**DisplayData** (broadcast to all workers):
- `TopicData`: Map of topic → FloatTopicData/StringTopicData/BooleanTopicData
- `Percentiles`: Map of PercentileKey → float64 (only registered percentiles)
- Helpers: `GetFloat(topic)`, `GetPercentile(topic, percentile, window)`, `GetString(topic)`, `GetBoolean(topic)`, `GetJSON(topic, result)`, `SumTopics(topics)`
- **Topic guarantee**: statsWorker waits for all expected topics; helpers that panic are safe

**MQTTSender** (src/mqtt_sender.go):
- `Send(msg)` - Raw MQTT message
- `CallService(domain, service, entityID, data)` - HA service via Node-RED proxy
- `CreateBatteryEntity(...)` - HA entity via MQTT discovery

**BatteryConfig** (src/battery_config.go): Shared config with inflow/outflow topics, calibration settings. Helpers: `CalibConfig()`, `SOCConfig()`, `BuildBaselineInverterConfig(battery2, battery3)`, `BuildDynamicInverterConfig(battery2, battery3)`

**Inverter types** (src/inverter_common.go): `PowerRequest`, `PowerLimit`, `InverterInfo`, `BatteryInverterGroup`, `BatteryOverflowState`, `ModeState`. Shared helpers: `checkBatteryOverflow`, `forecastExcessRequest`, `applyInverterChanges`, etc.

**Governor Package** (src/governor/):
- **SteppedHysteresis**: Converts continuous values to discrete steps with separate enter/exit thresholds. Constructor: `NewSteppedHysteresis(steps, ascending, increaseStart, increaseEnd, decreaseStart, decreaseEnd)`. Call `Update(value)` to get current step.
  - Ascending mode (value↑ → step↑): Overflow, SOC Limits
  - Thresholds linearly interpolated from start→end for steps 1 through N
- **RollingMinMax**: `NewRollingMinMax(minutes)`, `NewRollingMinMaxSeconds(seconds)`, `NewRollingMinMaxHours(hours)`. `BucketMinPercentile(p)` returns p-th percentile of per-bucket minimums.

### Statistics Algorithm

Time-weighted percentiles: weight = duration until next reading. P50 = median, P90 = high, P100 = max. Last known value preserved if no messages.

**Percentile Registry** (src/stats.go): Add to `requiredPercentiles` map when worker needs new percentile/window combination. `GetPercentile` panics if unregistered.

### Message Flow

```
MQTT → mqttWorker → statsWorker → broadcastWorker → downstream workers
                                                  → batteryCalibWorker (×2)
                                                  → batterySOCWorker (×2)
                                                  → baseline-input-bridge → baselineInverterControl → baselineDebugChan ─┐
                                                  → dynamic-input-bridge  → dynamicInverterControl  → dynamicDebugChan  ─┤→ debugAggregatorWorker → HA
                                                  → powerExcessCalculator → dumpLoadEnabler
                                                  → debugWorker (if --debug)

Outgoing: workers → MQTTMessage → mqttOutgoingChan → mqttSenderWorker → MQTT
Inverters: baselineInverterControl → inverterOutgoingChan → mqttInterceptorWorker → mqttOutgoingChan
Dynamic: dynamicInverterControl → mqttOutgoingChan (direct, bypasses interceptor)
```

**Calibration loop**: calibWorker → MQTT attributes → HA statestream → MQTT → statsWorker → SOCWorker

### Input Extraction Pattern

The baseline and dynamic controllers take typed input channels (`<-chan BaselineInput`, `<-chan DynamicInput`) for testability. In main.go, a bridge goroutine reads DisplayData, calls `ExtractBaselineInput(data, config.Input)` or `ExtractDynamicInput(data, config.Input)`, and forwards to the controller's input channel.

### Concurrency

- `SafeGo` wraps goroutines with panic recovery
- Buffered channels: 10 for data, 100 for outgoing MQTT
- Context for lifecycle management; any panic shuts down app

### Adding Downstream Workers

1. Create worker receiving `<-chan DisplayData`
2. Create channel: `newChan := make(chan DisplayData, 10)`
3. Launch: `SafeGo(ctx, cancel, "name", func(ctx) { worker(ctx, newChan) })`
4. Add to `downstreamChans` slice

### HA Service Calls

Topic: `powerctl/ha/call_service` (`TopicCallServiceProxy`)
```json
{"domain": "switch", "service": "turn_on", "entity_id": "switch.example"}
```

### Entity State Tracking

**Never track HA state locally** - external actors can change it. Subscribe to state topic and read from DisplayData:
```go
data.GetBoolean(stateTopic)  // switches
data.GetString(stateTopic)   // selects
```

### Configuration

MQTT credentials in `.env` (see `.env.example`): `MQTT_USERNAME`, `MQTT_PASSWORD`, `MQTT_CLIENT_ID`. Persistent-state dir via `--data-dir` or `POWERCTL_DATA_DIR` (default: cwd); holds `state.toml`.

**Flags:**
- `--force-enable`: Bypass enabled switches (local dev)
- `--debug`: Interactive debug worker
- `--data-dir`: Directory for `state.toml` persistent control state (default `$POWERCTL_DATA_DIR` or cwd)

## Code Style

- If >3 arguments to function, put each on new line (shared-type args count as 1)
- Before committing, update CLAUDE.md if necessary, and consolidate it to keep it as small as possible
