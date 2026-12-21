# Strategy planner — design sketch

Status: sketch, nothing built. Replaces the day-scale strategy inside
`dynamic_inverter_control.go` (intent, PW offset curve, B3 balance, forecast
charge limit, tariff block, car gating). Second-scale safeties stay procedural.

## Shape

```
forecasts ─┐
weights   ─┼─► planner (every 10 min) ─► Mode ─► fast layer (every reading) ─► Multiplus setpoint
state     ─┘        │                             ▲
                    └─► plan + cost breakdown ─► HA      safeties, explicit priority order
```

The planner picks a mode for "now" from a plan to 06:00 three days on. The fast layer turns the
mode into a setpoint each reading and clamps it. The planner never sees volts,
hertz or amps; the fast layer never sees forecasts or prices.

## 0. Groundwork (no behaviour change)

- **Clock injection** — `time.Now()` is read inside `calculateDynamicSetpoint`,
  `stepVoltageCap`, `updateFrequencyCap`. Add `Now time.Time` to `DynamicInput`
  (and `BaselineInput`), set by the bridge.
- **Snapshot recorder** — append `DynamicInput` + `BaselineInput` as JSONL to
  `<data-dir>/snapshots/YYYY-MM-DD.jsonl`, per reading. For **fast-layer**
  replay: exactly what the controllers saw, including the Cerbo topics HA
  doesn't have, at second resolution. Not needed by the simulation.
- **Replay** — `powerctl replay <files>` feeds snapshots through the controllers
  with the recorded clock. Regression fixtures for incidents (e.g. 2026-10-17).
- **History from HA** — the simulation is 10-min energy bookkeeping, so HA
  history / long-term statistics (house load, solar 1–5, SOCs, car, miner) are
  enough to validate it and build the load profile. No new recording needed.

## 1. Fast layer split

- **Dynamic**: keep the constraint algebra. Replace the emergent `lo>hi`
  tie-break with an explicit ordered list (frequency > transfer > export >
  voltage > SOC floor > CCL/CVL > house-side charge cap > intent), each named,
  so debug reports "bound by X" generically and `nearCap` goes away.
- Intent comes from the mode, not from `intentConstraint`. Remove PW offset,
  B3 balance, forecast charge limit, tariff block, car gating once the planner
  is live. CCL/CVL overflow stay (they are physics, not strategy).
- **Baseline (B2)**: unchanged rules. Its forecast-excess/overflow/baseline
  logic is mirrored in the simulation, not moved.

## 2. Mode (planner → fast layer contract)

| Mode | Fast-layer meaning |
|---|---|
| Fixed charge 500–3500W (500W steps) | charge at that rate, capped live to the surplus so PW2 never discharges and the grid never imports to feed B3 |
| Idle | target 0 |
| Fixed discharge 500–3500W (500W steps) | hold that discharge; above the house gap it fills PW2, then exports (slow PW2 top-ups, moderate selling) |
| Half | when short, cover ½ the house gap |
| Match | when short, cover the house gap (today's `houseLoadMax − generation`) |

Half and Match also carry a surplus side: with a surplus, charge up to 0 or
500–3500W (0 leaves it to PW2). Overcast with the batteries low is Match /
charge 3500W: B3 carries the house and catches every break in the cloud.

A 10-min slot is short or in surplus on average, so the side it isn't on can't
be priced from the slot itself: every option that behaves the same in the slot
ties. After the solve, the planner settles it by pricing those options against
the slot with the gap flipped (a 3.5kW break in the cloud, or a 1kW dip), using
the same value function: so whether B3 or PW2 catches the break, and whether a
fixed charge keeps going or B3 covers the dip.

Plus the car and `Miner` (Off 0W / Eco ~850W / Standard ~1350W).

The car is off, 8A or 16A (at a nominal 240V). Fixed rates only: following the
surplus (an Excess mode, dropped) meant a command to the car every minute, and
each one goes through Tesla's metered Fleet API. Changing between on modes is free. Stopping while plugged in and
short costs Car Stop Cost; stopping when full or in the spare band is free, and so is the first stop
of a car that started by itself (the previous plan didn't have it on). Whether
the car is charging is part of the state, so the stop is priced exactly and the
planner starts only when it expects the run to pay.

The car's value per kWh depends only on its SOC, in three bands split at Car
Grid Charge Below (A) and Car Solar Charge Below (B), priced off the tariff:

| SOC | Value | So it |
|---|---|---|
| 0–A | night import + 2¢ | buys at the night rate to reach A |
| A–B | peak export → base export + 1¢, linear | takes surplus over selling it |
| B–100% | base export − 1¢ → $0, linear | only takes what would be curtailed |

It falls the whole way, so each kWh is worth no more than the one before. It
was tried as a bonus on car charge "from solar" instead, but storage moves
energy in time: B3 into the car tonight and the grid for the house in the
morning earned the bonus on grid energy. Valuing the car by SOC alone leaves
where its energy comes from to the planner's prices, which already know what a
kWh in B3 will save later.

PW2 can be forced to discharge, only in a weekday peak (07–11, 17–21). Forcing
may start in any peak slot and holds to the window's end (or an outage, when
PW2 can't export): once its budget is
spent PW2 is back to self-consumption and soaks up B3's export for the rest of
the peak, so the planner starts late enough to finish at the end. The planner votes it into the
discharge arbiter while Planner Active is on, so Force On/Off and safety vetoes
still win. Forced, PW2 covers the house and tops export up to 5kW after
generation and B3 (so B3's discharge sets PW2's share), doesn't charge, and
stops 5.5kWh below where it began the peak (not below the 22% reserve the
discharge sets): it can't last a whole peak. That floor is fixed per window
when the plan is built, from where PW2 was when the vote went on, or the
previous plan's projection for where it starts forcing (else the window
start), or now; the vote drops at the
same floor, so the plan and PW2 stop together. Whether PW2 is forced is in the
state only in peak slots past a window's first.

Changes to what B3 does are kept steady by the hold margin, in every slot of
the forward roll: a slot carries on with the last one's level unless changing
beats it by the margin. Moving to Half or Match is free. Only B3's level is
held: the car, miner and PW2 take the best choice alongside it (holding the
whole action let a marginal B3 put off starting the car every replan, all
night). The value function
assumes later changes are free (the previous action isn't in the state; that
would multiply it by ~17), so the hold is slightly too willing to change: it
counts the switch it's making, not the switch back.

The miner is a planner decision made only at two fixed daily decision points,
morning and evening, 12h apart (times are HA settings), and is never touched by
the fast layer (no cycling). Any mode may be chosen at either point; at most two
changes a day, each held ≥12h. (Stricter variant if wanted: evening may only
lower.) The constraint exists to limit **thermal cycling** of the hashboards, so:

- Each change carries a transition cost scaled by the size of the swing
  (Off↔Standard > Off↔Eco > Eco↔Standard), so a decision point is only used
  when the gain outweighs the wear, and Eco is preferred over Off when merely
  trimming overnight.
- No micro-optimising: at a decision point the miner runs only if the best plan
  with it running beats the best plan with it off by a clear margin (a single
  HA "miner hurdle" weight, $); a marginal call means off.
- **Grid down:** the miner is stopped at once and stays off until the grid is
  back; it then waits for the next decision point rather than restarting
  (outages can flap). This is the only miner change outside a decision point,
  and it only ever turns it off. The planner models assumed-outage slots with
  the miner off.
- Each decision point is acted on at most once: the last decision is recorded
  in `state.toml`, so a powerctl restart near a decision time can't cause a
  second change. Stale plan / planner failure holds the current mode. The current excess-driven
`dumpLoadEnabler` goes away. Its usual overnight role falls out of the costs
rather than a rule: overnight surplus (e.g. B2's 510W baseline over a light
house load) can't be sold because PW2 absorbs it first, so the alternative to
mining is shuffling battery energy into PW2 with round-trip loss and wear. If
the costs don't produce the overnight preference in shadow mode, tune the
weights before adding a rule.

Fallback when the plan is stale (>20 min) or the planner errors: Match,
car off, miner holds its current mode — roughly today's default behaviour.

## 3. Forecasts

- **Solar**: Solcast `detailedForecast` for today, tomorrow and day 3 (only
  today is subscribed now). P50 only, scaled per array by
  static multipliers in config (as `SolarMultiplier` does for B3 today) —
  Solar 1 and 2 (house/powerhouse AC), Solar 3+4 (B3 DC), Solar 5 (B2). The
  115% target hack goes; any caution comes from the load forecast percentile.
- **House load**: base profile per 10-min slot × weekday/weekend, stored as
  percentiles, from history with controlled loads (car, miner) subtracted.
  Planner uses the percentile set by the load forecast percentile. Later: AC
  term from forecast temperature if residuals show it.
- **Findings (2026-12-12, HA history 14 Aug – 11 Dec):**
  - `home_sweet_home_load_power_2` includes the miner (`miner1_cur_load`,
    step ratio 1.06) and the car (`plb942_charger_power`, 0.93), so
    base = load − miner − car. `car_charge_rate` is dead (always 0). The old
    integration stopped updating 2026-12-18; the car is now
    `plb942_fleet_charging_power`, a template helper on the Fleet device
    (charger volts × amps while charging; Fleet's own power is whole kW).
  - Base load averages 26.5 kWh/day. A 28-day median (weekday/weekend) misses
    day totals by 14% on average, overnight (17–07) 14%, evening (17–23) 18%,
    daytime 19%; "same as yesterday" is 17–26%.
  - It under-predicts by ~5% because base load has risen steadily, 16 → 30
    kWh/day from Aug to Dec; the 28-day P75 covered only 62–70% of days, so the
    load forecast percentile must sit above its nominal value. The lounge AC
    explains ~3 kWh/day of the rise; the other ~9 kWh/day is likely seasonal
    (powerhouse fan ~100W in daylight, pool pump ~100W × 12h, unmetered AC
    units). A slow seasonal drift is handled by the rolling window + load forecast percentile;
    add a temperature term only if hot days show up as misses.
  - The miner averages 11–21 kWh/day, comparable to the base load.

## 4. Simulation (`src/planner/sim.go`, pure, no I/O)

`Step(state, action, slot) → (state', flows)` where

- `state` = B3 Wh, PW2 Wh, car Wh-short-of-target (coarse)
- `slot` = 10-min exogenous inputs: per-array solar, base load, B2 output,
  import/export price, grid assumed up
- `flows` = import, export, curtailed, car kWh, PW2 throughput, B3 throughput

Rules per slot:
1. B2 output from the precomputed B2 trajectory (§5).
2. Multiplus power from the mode, limited by the 4.5kW cable
   (Solar 1 + B2 + MP2), B3 floor 10% / capacity, conversion loss (10%).
3. House balance: load − Solar 2 − cable power = gap.
4. PW2 passive: covers a positive gap down to 10%; absorbs a negative gap up
   to full (rate-limited ~5kW); remainder is import/export, export capped at
   5.5kW, excess curtailed (miner absorbs curtailment up to its draw).
5. Car draws 8A or 16A (nominal 1920/3840W — the voltage swings) when plugged in.
6. Grid down (per slot): no import — a shortfall PW2 can't cover is
   *unserved* (the house goes dark); no export — surplus is curtailed.

Validated by replaying recorded days with the Multiplus driven by its recorded
power (`SIM_CSV=… go test -tags simvalidate ./src/planner/`). Efficiencies,
standby draws, the cable loss (0.77Ω, confirmed) and a 56W unmetered site loss
were fitted from 60 days of HA history. Over 58 days: B3 energy within
0.2 kWh/day of its measured DC power, PW2 end-of-day SOC within 2.3pp,
import 0.2 kWh/day and export 0.5 kWh/day off. B3 is checked on DC energy, not
SOC: the SOC reading misbehaves around 30% and 10%. B2 can't be checked (its SOC
is made up); the replay uses its recorded inverter output. A few days drift
25–40pp in PW2 mid-day and recover by evening: Tesla's non-optional
calibration, where the SOC hangs before dropping. Replanning from live SOC every
10 minutes absorbs it, so it isn't modelled.

## 5. B2 trajectory

Precomputed once per replan from B2 SOC + Solar 5 forecast: day → pace to full
by solar end; night → 510W pair; full → overflow. Uses an **effective
capacity** parameter, not nameplate 9.5kWh (suspected bad cell). Independent of
planner decisions, so it is an input, not a state dimension.

## 6. Planner (`src/planner/plan.go`)

Backward DP over 10-min slots from now to 06:00 three days on (54–78h,
Solcast's today, tomorrow and day 3 plus day 3's night).

- Grid: B3 0.5kWh (~88) × PW2 0.5kWh (~27) × car SOC (up to 8: where
  the car is, then A, ¼ ½ ¾ of the way to B, B, half way to full and 100%
  above it, to its limit; none below A, where it charges whatever else is on) × car
  charging (2, only while it could charge) × miner mode (3); linear
  interpolation of the value function between grid points. Both car states
  take the same actions and differ only by the stop, so one scan prices both.
- Actions: idle, Match, Half and 7 charge and 7 discharge levels, × car off /
  8A / 16A;
  the 3 miner modes are additionally offered only in the slots at the miner
  decision points.
- Charge levels are pruned per slot without approximation: the simulation caps
  a level to the forecast surplus, so every level above it gives the same
  result and only the first is evaluated. No surplus (night, or the forecast
  says none) means no charge levels at all.
- ≈ 57k × 22 × 288 ≈ 360M step evaluations as an upper bound — a second or two
  in Go, much less after pruning. No
  sliding/coarse horizon needed; add it only if profiling says so.
- Slot cost: `import×price − export×price − car value (its bands integrated
  over the charge added) − miner_kWh×mining_value + PW2_kWh×wear
  + miner_transition_cost + car_stop_cost`.
  Floors are infeasible; unserved load costs far more than anything else. The
  current miner mode is read from live state.
- Terminal value: stored kWh × the base export price. The horizon ends at 06:00
  three days on, after Solcast's last forecast day and its night, which is far
  enough that this value no longer steers the first slot: valuing it at $0 or
  $0.40 left every decision unchanged, where ending a day earlier it moved the
  next 12h by 8kWh when tomorrow was overcast. Each extra day would only move
  the question of where to end; a whole forecast night is the known point.
- Output: mode per slot, projected SOC curves, slot 0's choice against Idle
  broken down by term, and the next miner decision against the best other miner
  mode, each rolled to the end of the plan and summed by term. With ~17 options a
  runner-up is a neighbouring level a few cents away and says nothing; what
  matters is what B3 does versus nothing, and where the spare energy goes
  (export versus mining).
- Built (`Solve` in `src/planner/plan.go`): the value function is solved
  backward over the grid, then the plan is rolled forward from the actual state,
  choosing each slot afresh rather than snapping to grid points. Slots are
  10 min for the first 6h, 30 min to 24h and 1h after (`coarsenHorizon`,
  averaging powers, each merged slot starting on a multiple of its length and
  never spanning a price, peak, outage or miner-decision change): only slot 0
  is acted on and the plan is redone every 10 min, so far slots only steer the
  near ones. Slot 0 and B3 at 6h matched the all-10-min solve in the tests;
  the published plan is expanded back to 10 min. The worst case (78h, car
  plugged in throughout, a peak every day) takes ~9.5s on an M1 with the car nearly empty (8 car points; ~4s at 73%), ~26s at
  10 min throughout. B3 is gridded at 500 Wh: at
  1000 Wh a 10-min slot moves less than one step, so interpolation noise made
  the Multiplus jump between near-equal timings (twice the setpoint travel and
  jumps over 1.5 kW for the same cost). Finer than 500 Wh, or PW2 below
  500 Wh, changed nothing measurable. Consecutive slots and replans are kept
  from flapping by the hold margin.

### Grid down

The planner can't know when the grid will fail or return, so it assumes:
- **Grid down now:** down for the next N hours (HA setting), then up. As the
  outage runs on, each replan pushes the assumed restore out again.
- **`powerctl_expecting_power_cuts` on:** plan as if the outage starts now, so
  the plan keeps PW2 room and battery reserve.
- Otherwise: up.

A change in grid status or expecting-cuts replans at once rather than waiting
for the 10-min cadence.
Unserved load dominates the cost, so a planned outage keeps the house lit
before anything else. The fast layer's outage behaviour (frequency limits,
B2 generation cap) is unchanged.

## 7. Settings (HA numbers on the Powerctl Planner device, durable in `state.toml`)

The planner minimises total dollars over the plan:

    import paid − export earned − car value − mining value
      + PW2 wear + miner changes + early car stops − value of energy stored at the end

Most settings are prices in that sum; the two margins only break near-ties.
Each number carries this description as a `description` attribute.

| Setting | Unit | Meaning |
|---|---|---|
| Car Grid Charge Below | % | A: below it the car buys at the night rate |
| Car Solar Charge Below | % | B: up to it surplus goes into the car over selling; above it, only what would be curtailed |
| PW2 Wear Cost | $/kWh | Per kWh in or out of PW2; makes B3 go first |
| Mining Value | $/kWh | What a kWh into the miner earns; follows BTC/NZD |
| Miner Change Cost | $ | Per miner mode change, pro rata by watts |
| Miner Start Margin | $ | Miner runs at a decision point only if it wins by this |
| Plan Hold Margin | $ | What B3 is doing is kept unless a change beats it by this, slot to slot and replan to replan |
| Car Stop Cost | $ | Stopping the car while plugged in, short of its limit and below B |
| Load Forecast Percentile | % | Which percentile of the last 28 days' base load to plan for |
| Current Load Blend Hours | h | Forecast starts at current base load and moves linearly to history over this long |
| Assumed Outage Length | h | How long a current/expected outage is planned to last |
| Miner Morning / Evening Decision Hour | h | The miner's two daily decision points |
| B2 Effective Capacity | kWh | What B2 really holds |
| Car Battery Capacity | kWh | Converts car % to kWh |

Prices come from the shared Octopus constants (`ImportPrice`, `ExportPrice`).

## 8. Publishing

- `sensor.powerctl_plan_mode` (current mode) with attributes: per-slot modes,
  projected B3/PW2/car SOC, solar and load forecast used. Graph on a dashboard.
- `sensor.powerctl_planner_reason`: slot 0 against Idle (or held, and what
  would have been better). `sensor.powerctl_planner_miner_reason`: the next
  miner decision against the best other mode.
- Slot 0's action goes to the dynamic controller on a channel (in-process).
- Switch `powerctl_planner_active` (durable, starts off): off = shadow (plan
  published, the rules drive B3); on = a fresh plan drives B3. A plan older than
  20 min (two missed replans) falls back to the rules, shown in the debug table
  as "Plan stale: …". The car is driven by `carControl` while
  `powerctl_car_control` is on and it's plugged in at home; the miner is not
  actuated yet.

## 9. Order of work

Planner track (the planner package is pure and takes `now` as an argument, so it
needs none of §0):

1. Pull HA history; build the load profile and check day/evening total error
   (§3).
2. Simulation + validation against HA history (§4, §5).
3. Planner + weights + publishing in shadow (§6–8).
4. Split the dynamic controller: the rule-based strategy (`legacyIntent`) and the
   plan (`planIntent`) are interchangeable strategies under one set of safeties,
   chosen by `powerctl_planner_active`. Done for B3.
5. Planner drives the car switch (done) and the miner at decision points.
6. Delete the old strategy code once the plan has run for a while.

Fast-layer track, independent: clock injection, snapshot recorder, replay (§0),
then the priority list + generic "bound by" debug (§1), behaviour-neutral.

## Open questions

- Import/export prices per band, and the rebate value in practice.
- Does Solcast model one site or several? Which arrays does it cover?
- Car: plugged-in sensor, charge rate, target SOC / deadline (if any).
- Does `house_load_power_2` include the car charger, miner, AC?
- PW2: reserve %, max charge/discharge rate, behaviour at the export cap.
- B2 effective capacity (needs BMS access or energy-meter estimate).
