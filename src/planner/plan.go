package planner

import (
	"math"
	"runtime"
	"slices"
	"sync"
	"time"
)

// Weights are the preferences the planner trades off, in dollars. They live in
// HA so they can be tuned by watching the plan.
type Weights struct {
	// The car's value per kWh by its charge, in three bands split at
	// Params.CarGridSOC and CarSolarSOC: below the first CarGrid (over the night
	// import price, so it buys when low); then falling in a straight line from
	// CarSolarHi to CarSolarLo (over export, so it takes surplus over selling);
	// then from CarSpare (under export) to $0 at full, so it only takes what
	// can't be sold.
	CarGrid, CarSolarHi, CarSolarLo, CarSpare float64
	// CarStop is charged for stopping the car while it's plugged in and short
	// of the spare band, so it charges in runs rather than flickering. Stopping
	// in the spare band, or when it's unplugged, is free.
	CarStop  float64
	PWWear   float64 // $/kWh through PW2, charge and discharge
	Unserved float64 // $/kWh of load that goes dark; dwarfs everything else

	// StorageValue is what each kWh left stored at the end of the horizon (B3
	// and PW2 above their floors) is worth. End the horizon far enough out and
	// it stops mattering to the first slot.
	StorageValue float64

	MinerTransition float64 // $ per full Off↔Standard swing, pro rata by watts
	MinerHurdle     float64 // $ the miner must win by at a decision point

	// HoldMargin is how much better than carrying on the new best must be to
	// change what B3 is doing: in the first slot against the previous plan's
	// choice, and in each later slot against the slot before. Near-ties
	// otherwise flip the choice from slot to slot and replan to replan. Moving to
	// Half or Match is free: they follow the load anyway.
	HoldMargin float64
}

// PlanSlot is one slot of the horizon: the exogenous inputs plus prices.
type PlanSlot struct {
	Start time.Time
	Slot
	ImportPrice   float64 // $/kWh
	ExportPrice   float64 // $/kWh
	MiningPrice   float64 // $/kWh the miner earns; follows BTC/NZD, so per slot
	MinerDecision bool    // the miner may change mode at the start of this slot
	// PWPeak marks a peak-tariff slot, the only time PW2 may be forced to
	// discharge. Forcing may start in any peak slot and holds to the window's
	// end: once PW2's budget is spent it is back to self-consumption and soaks
	// up B3's export, so it pays to finish late, not start early.
	PWPeak bool
}

// Grid sets the resolution of the state the planner searches over. Values
// between grid points are interpolated.
type Grid struct {
	B3StepWh  float64
	PWStepWh  float64
}

// DefaultGrid is fine enough that a 10-min slot spans more than one B3 step
// (coarser, interpolation noise makes the plan jumpy), and coarse
// enough to solve in well under the replanning interval.
var DefaultGrid = Grid{B3StepWh: 500, PWStepWh: 500}

// PlanStep is one slot of the plan, rolled forward from the actual state.
type PlanStep struct {
	Start  time.Time
	Hours  float64 // the slot's length
	Action Action
	State  State // at the start of the slot
	Flows  Flows
	Cost   Breakdown // this slot's cost by term, $; Future unused
}

// Breakdown splits the cost of one choice for the first slot into its terms, in
// dollars (positive = costs money). Future is the cost of the rest of the plan
// from where this choice leaves the batteries.
type Breakdown struct {
	Action                                                        Action
	Import, Export, Car, Mining, PWWear, Unserved, Miner, CarStop float64
	Future                                                        float64
}

// Total is the full cost of the choice.
func (b Breakdown) Total() float64 {
	return b.Import + b.Export + b.Car + b.Mining + b.PWWear + b.Unserved + b.Miner + b.CarStop + b.Future
}

// Plan is the planner's output. Chosen is the first slot's choice and Idle the
// same slot left idle, for explaining what B3 is doing. Held means Chosen is the
// previous plan's choice, kept because Better (the new best) didn't beat it by
// HoldMargin. Miner explains the first miner decision in the plan, nil if none.
type Plan struct {
	Steps  []PlanStep
	Chosen Breakdown
	Idle   Breakdown
	Better Breakdown
	Held   bool
	Miner  *MinerChoice
}

// MinerChoice compares the miner mode chosen at a decision point with the best
// other mode, each rolled forward from there to the end of the plan and summed
// by term (Future is minus the value of the energy stored at the end).
type MinerChoice struct {
	Start       time.Time
	Chosen, Alt Breakdown
}

// solver holds one solve's grid and value function.
type solver struct {
	p   Params
	w   Weights
	h   []PlanSlot
	b3  []float64 // grid axes, Wh
	pw  []float64
	car []float64
	// carStates is 2 when the car could charge in the horizon (whether it's
	// charging is then part of the state, so a stop can be priced), else 1.
	carStates int
	// pwStates[t] is 2 where slot t is inside a peak window past its decision
	// (whether PW2 is forced carries into it), else 1.
	pwStates []int
	// v[t] is the minimum cost from the start of slot t to the end of the
	// horizon, for every grid state; v[len(h)] is minus the terminal value.
	v [][]float64
}

// running is what carries between slots besides the batteries: the miner's
// mode, whether the car is charging and whether PW2 is forced to discharge.
type running struct {
	miner Miner
	car   bool
	pw    bool
}

// after is what is running once a is taken.
func after(a Action) running { return running{a.Miner, a.Car != CarOff, a.PWForce} }

func (s *solver) idx(t, b, p, c int, r running) int {
	on, pw := 0, 0
	if r.car && s.carStates > 1 {
		on = 1
	}
	if r.pw && s.pwStates[t] > 1 {
		pw = 1
	}
	return ((((b*len(s.pw)+p)*len(s.car)+c)*s.carStates+on)*s.pwStates[t]+pw)*3 + int(r.miner)
}

// size is the number of states in v[t].
func (s *solver) size(t int) int {
	return len(s.b3) * len(s.pw) * len(s.car) * s.carStates * s.pwStates[t] * 3
}

// Solve plans the horizon from s0 with the miner currently in miner0, by
// backward dynamic programming over (B3, PW2, car shortfall, car charging,
// miner mode), then rolls the plan forward from the actual state. prev is the
// previous plan's first-slot choice (nil if none), kept unless beaten by
// w.HoldMargin. The car counts as charging only if prev had it on, so a car
// that started by itself gets one free stop; PW2 is forced only if prev forced
// it.
func Solve(p Params, w Weights, g Grid, h []PlanSlot, s0 State, miner0 Miner, prev *Action) Plan {
	s := &solver{
		p:         p,
		w:         w,
		h:         h,
		b3:        axis(p.B3FloorWh, p.B3CapacityWh, g.B3StepWh),
		pw:        axis(p.PWFloorWh, p.PWCapacityWh, g.PWStepWh),
		carStates: 1,
	}
	// The car only adds to the state if it could charge: plugged in at some
	// point and below its limit.
	s.car = []float64{max(0, s0.CarShortWh)}
	if s0.CarShortWh > 0 && slices.ContainsFunc(h, func(x PlanSlot) bool { return x.CarPluggedIn }) {
		s.car, s.carStates = carAxis(p, s0.CarShortWh), 2
	}
	s.pwStates = make([]int, len(h)+1)
	for t := range s.pwStates {
		s.pwStates[t] = 1
		if t > 0 && t < len(h) && h[t].PWPeak && h[t-1].PWPeak {
			s.pwStates[t] = 2
		}
	}
	end := len(h)
	// One allocation for the whole table: hundreds of MB in per-slot pieces
	// spent a quarter of the solve in the allocator.
	total := 0
	for t := range s.pwStates {
		total += s.size(t)
	}
	table := make([]float64, total)
	s.v = make([][]float64, len(h)+1)
	for t := range s.v {
		s.v[t], table = table[:s.size(t):s.size(t)], table[s.size(t):]
	}
	for b := range s.b3 {
		for q := range s.pw {
			value := -s.terminal(State{B3Wh: s.b3[b], PWWh: s.pw[q]})
			for c := range s.car {
				for m := MinerOff; m <= MinerStandard; m++ {
					for on := range s.carStates {
						s.v[end][s.idx(end, b, q, c, running{m, on == 1, false})] = value
					}
				}
			}
		}
	}
	for t := len(h) - 1; t >= 0; t-- {
		s.sweep(t)
	}
	r0 := running{miner0, prev != nil && prev.Car != CarOff, prev != nil && prev.PWForce}
	return s.rollForward(s0, r0, prev)
}

// sweep fills v[t] from v[t+1], spreading the B3 rows across CPUs.
func (s *solver) sweep(t int) {
	var wg sync.WaitGroup
	rows := make(chan int, len(s.b3))
	for b := range s.b3 {
		rows <- b
	}
	close(rows)
	for range runtime.GOMAXPROCS(0) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for b := range rows {
				for q := range s.pw {
					for c := range s.car {
						st := State{B3Wh: s.b3[b], PWWh: s.pw[q], CarShortWh: s.car[c]}
						for m := MinerOff; m <= MinerStandard; m++ {
							for pw := range s.pwStates[t] {
								s.sweepState(t, st, running{m, false, pw == 1}, func(carOn bool, v float64) {
									s.v[t][s.idx(t, b, q, c, running{m, carOn, pw == 1})] = v
								})
							}
						}
					}
				}
			}
		}()
	}
	wg.Wait()
}

// sweepState gives the value of st with r running (r.car aside) to set, for
// the car off and, if the car has states, charging. The car's two states take
// the same actions and differ only by the stop, so one scan prices both.
func (s *solver) sweepState(t int, st State, r running, set func(carOn bool, v float64)) {
	x := s.h[t]
	stop := 0.0
	if x.CarPluggedIn && s.carStopCharged(st) {
		stop = s.w.CarStop
	}
	var bestScore, bestTotal [2]float64
	bestScore[0], bestScore[1] = math.Inf(1), math.Inf(1)
	s.scan(t, st, r, func(bd Breakdown, score float64) {
		for on := range s.carStates {
			sc, tot := score, bd.Total()
			if on == 1 && bd.Action.Car == CarOff {
				sc, tot = sc+stop, tot+stop
			}
			if sc < bestScore[on] {
				bestScore[on], bestTotal[on] = sc, tot
			}
		}
	})
	set(false, bestTotal[0])
	if s.carStates > 1 {
		set(true, bestTotal[1])
	}
}

// best returns the best choice for slot t from state st with r running, and
// the best for each miner mode it could move to (+Inf where it can't). Scores
// carry the miner hurdle; the Breakdowns don't.
func (s *solver) best(t int, st State, r running) (best Breakdown, byMiner [3]scored) {
	for i := range byMiner {
		byMiner[i].score = math.Inf(1)
	}
	s.scan(t, st, r, func(bd Breakdown, score float64) {
		if score < byMiner[bd.Action.Miner].score { // ties keep the first, so order is preference
			byMiner[bd.Action.Miner] = scored{bd, score}
		}
	})
	top := scored{score: math.Inf(1)}
	for _, b := range byMiner {
		if b.score < top.score {
			top = b
		}
	}
	return top.Breakdown, byMiner
}

// scan visits every choice for slot t from state st with r running, with its
// score: its total plus, for running the miner at a decision point, the hurdle.
func (s *solver) scan(t int, st State, r running, visit func(bd Breakdown, score float64)) {
	x := s.h[t]
	miners := []Miner{r.miner}
	switch {
	case x.GridDown:
		miners = []Miner{MinerOff} // stopped at once, and stays off until a decision point
	case x.MinerDecision:
		miners = []Miner{MinerOff, MinerEco, MinerStandard}
	}
	cars := []CarMode{CarOff}
	if x.CarPluggedIn && st.CarShortWh > 0 {
		cars = append(cars, Car8A, Car16A)
	}
	forces := []bool{false}
	switch {
	case x.GridDown:
		// PW2 forms the grid and can't export, so a held force lapses (a plan
		// that kept it voted PW2's discharge on through 2026-12-21's cuts).
	case x.PWPeak && r.pw:
		forces = []bool{true}
	case x.PWPeak && !x.GridDown:
		forces = []bool{false, true}
	}

	consider := func(a Action) Flows {
		bd, f := s.evaluate(t, x, st, r, a)
		score := bd.Total()
		if a.Miner != MinerOff && x.MinerDecision && !x.GridDown {
			score += s.w.MinerHurdle // a marginal call means off
		}
		visit(bd, score)
		return f
	}
	for _, mi := range miners {
		for _, car := range cars {
			for _, force := range forces {
				for _, a := range []Action{{Mode: Fixed}, {Mode: Match}, {Mode: Half}} {
					a.Car, a.Miner, a.PWForce = car, mi, force
					consider(a)
				}
				// A level past what the surplus, the cable or B3 allows is capped to
				// it, so every higher level gives the same result: stop at the first
				// one that is capped.
				for _, lvl := range Levels {
					a := Action{Mode: Fixed, SetW: lvl, Car: car, Miner: mi, PWForce: force}
					if f := consider(a); f.MP2W < lvl-1e-6 {
						break
					}
				}
				for _, lvl := range Levels {
					a := Action{Mode: Fixed, SetW: -lvl, Car: car, Miner: mi, PWForce: force}
					if f := consider(a); f.MP2W > -lvl+1e-6 {
						break
					}
				}
			}
		}
	}
}

type scored struct {
	Breakdown
	score float64
}

// evaluate costs one action for slot t (with inputs x, normally s.h[t]) from
// state st, including the rest of the plan from where it leaves the batteries.
func (s *solver) evaluate(t int, x PlanSlot, st State, r running, a Action) (Breakdown, Flows) {
	next, f := Step(s.p, st, a, x.Slot)
	b := s.stepCost(x, st, r, a, f)
	b.Future = s.lookup(t+1, next, after(a))
	return b, f
}

// stepCost is the cost of taking a in one slot, changes from r included.
func (s *solver) stepCost(x PlanSlot, st State, r running, a Action, f Flows) Breakdown {
	b := s.slotCost(x, f)
	b.Car = -s.carValue(st, f.CarWh)
	b.Action = a
	if a.Miner != r.miner && !x.GridDown {
		b.Miner = s.w.MinerTransition * math.Abs(s.p.MinerW[a.Miner]-s.p.MinerW[r.miner]) / s.p.MinerW[MinerStandard]
	}
	if r.car && a.Car == CarOff && x.CarPluggedIn && s.carStopCharged(st) {
		b.CarStop = s.w.CarStop
	}
	return b
}

// carSOC is where st has the car, 0 to 1.
func (s *solver) carSOC(st State) float64 {
	return (s.p.CarLimitWh - st.CarShortWh) / s.p.CarCapacityWh
}

// carStopCharged is whether stopping the car at st costs CarStop: short of
// its limit and below the spare band.
func (s *solver) carStopCharged(st State) bool {
	return st.CarShortWh > 1 && s.carSOC(st) < s.p.CarSolarSOC
}

// carValue is what wh more in the car is worth from where st has it: the
// band values integrated over the charge it adds.
func (s *solver) carValue(st State, wh float64) float64 {
	if wh <= 0 {
		return 0
	}
	from := s.carSOC(st)
	to := from + wh/s.p.CarCapacityWh
	a, b := s.p.CarGridSOC, s.p.CarSolarSOC
	kWh := s.p.CarCapacityWh / 1000
	return kWh * (band(from, to, 0, a, s.w.CarGrid, s.w.CarGrid) +
		band(from, to, a, b, s.w.CarSolarHi, s.w.CarSolarLo) +
		band(from, to, b, 1, s.w.CarSpare, 0))
}

// band integrates, over from..to, a value falling in a straight line from v0
// at lo to v1 at hi (zero outside lo..hi).
func band(from, to, lo, hi, v0, v1 float64) float64 {
	x0, x1 := max(from, lo), min(to, hi)
	if x1 <= x0 {
		return 0
	}
	at := func(x float64) float64 { return v0 + (v1-v0)*(x-lo)/(hi-lo) }
	return (x1 - x0) * (at(x0) + at(x1)) / 2
}

func (s *solver) slotCost(x PlanSlot, f Flows) Breakdown {
	return Breakdown{
		Import:   f.ImportWh / 1000 * x.ImportPrice,
		Export:   -f.ExportWh / 1000 * x.ExportPrice,
		Mining:   -f.MinerWh / 1000 * x.MiningPrice,
		PWWear:   (f.PWChargeWh + f.PWDischargeWh) / 1000 * s.w.PWWear,
		Unserved: f.UnservedWh / 1000 * s.w.Unserved,
	}
}

// terminal is the value of the energy left stored at the end of the horizon.
func (s *solver) terminal(st State) float64 {
	stored := (max(0, st.B3Wh-s.p.B3FloorWh) + max(0, st.PWWh-s.p.PWFloorWh)) / 1000
	return stored * s.w.StorageValue
}

// lookup interpolates v[t] at st, multilinear across B3, PW2 and the car.
func (s *solver) lookup(t int, st State, r running) float64 {
	b0, b1, fb := bracket(s.b3, st.B3Wh)
	p0, p1, fp := bracket(s.pw, st.PWWh)
	c0, c1, fc := bracketCar(s.car, st.CarShortWh)
	v := s.v[t]
	at := func(b, p, c int) float64 { return v[s.idx(t, b, p, c, r)] }
	lerp := func(a, b, f float64) float64 { return a + (b-a)*f }
	return lerp(
		lerp(lerp(at(b0, p0, c0), at(b0, p0, c1), fc), lerp(at(b0, p1, c0), at(b0, p1, c1), fc), fp),
		lerp(lerp(at(b1, p0, c0), at(b1, p0, c1), fc), lerp(at(b1, p1, c0), at(b1, p1, c1), fc), fp),
		fb,
	)
}

// rollForward replays the plan from the actual state, choosing each slot's
// action afresh against the value function rather than snapping to the grid.
func (s *solver) rollForward(st State, r running, prev *Action) Plan {
	var plan Plan
	first, _ := s.best(0, st, r)
	if prev != nil {
		if held, ok := s.hold(0, st, r, first, *prev); ok {
			plan.Better, first = first, held
			plan.Held = true
		}
	}
	if !plan.Held {
		first.Action = s.counterpart(0, st, r, first.Action)
	}
	plan.Chosen = first
	idle := first.Action
	idle.Mode, idle.SetW, idle.AbsorbW = Fixed, 0, 0
	plan.Idle, _ = s.evaluate(0, s.h[0], st, r, idle)
	plan.Steps = s.roll(0, st, r, first.Action)
	plan.Miner = s.explainMiner(plan.Steps, r)
	return plan
}

// roll plays the plan forward from slot t0 and state st, taking a for slot t0
// and for every slot after the best choice (with its counterpart), unless
// carrying on with what B3 was doing is within HoldMargin of it.
func (s *solver) roll(t0 int, st State, r running, a Action) []PlanStep {
	steps := make([]PlanStep, 0, len(s.h)-t0)
	for t := t0; t < len(s.h); t++ {
		if t > t0 {
			a = s.next(t, st, r, a)
		}
		next, f := Step(s.p, st, a, s.h[t].Slot)
		c := s.stepCost(s.h[t], st, r, a, f)
		steps = append(steps, PlanStep{Start: s.h[t].Start, Hours: s.h[t].hours(s.p), Action: a, State: st, Flows: f, Cost: c})
		st, r = next, after(a)
	}
	return steps
}

// next chooses slot t's action, given that last slot took prev.
func (s *solver) next(t int, st State, r running, prev Action) Action {
	best, _ := s.best(t, st, r)
	if held, ok := s.hold(t, st, r, best, prev); ok {
		return held.Action
	}
	return s.counterpart(t, st, r, best.Action)
}

// hold is best with what B3 was doing in prev kept, and whether that's within
// HoldMargin of it. Only B3 is held: the car, miner and PW2 follow best, each
// steadied by its own costs, so a marginal B3 doesn't put off starting the car.
// Moving to Half or Match is never held: they follow the load anyway.
func (s *solver) hold(t int, st State, r running, best Breakdown, prev Action) (Breakdown, bool) {
	keep := best.Action
	keep.Mode, keep.SetW, keep.AbsorbW = prev.Mode, prev.SetW, prev.AbsorbW
	if best.Action.Mode != Fixed || keep == best.Action || !s.allowed(t, st, r, keep) {
		return best, false
	}
	held, _ := s.evaluate(t, s.h[t], st, r, keep)
	return held, held.Total() <= best.Total()+s.w.HoldMargin
}

// counterpart settles the half of a choice that the slot's average can't: a
// slot is either short or in surplus, so every option that behaves the same in
// it ties, though they differ when the gap flips for a moment (a break in the
// cloud, a cloud passing, a load starting). Among those, it picks the one that
// would do best if the gap flipped: in a short slot, a 3.5kW break in the
// cloud; in a surplus slot, a 1kW dip. That settles how much of a surplus Half
// and Match absorb, and whether a charge keeps going or B3 covers the dip.
func (s *solver) counterpart(t int, st State, r running, chosen Action) Action {
	x := s.h[t]
	_, f := Step(s.p, st, chosen, x.Slot)
	_, idle := Step(s.p, st, Action{Mode: Fixed, Car: chosen.Car, Miner: chosen.Miner, PWForce: chosen.PWForce}, x.Slot)
	h := x.hours(s.p)
	flipped := x
	if short := (idle.PWDischargeWh + idle.ImportWh + idle.UnservedWh) / h; short > 1e-6 {
		flipped.Solar1W += short + s.p.B3MaxChargeW
	} else {
		flipped.BaseLoadW += (idle.PWChargeWh+idle.ExportWh+idle.CurtailedWh)/h + 1000
	}

	candidates := []Action{chosen, {Mode: Fixed}}
	for _, lvl := range Levels {
		candidates = append(candidates, Action{Mode: Fixed, SetW: lvl}, Action{Mode: Fixed, SetW: -lvl})
	}
	for _, mode := range []Mode{Match, Half} {
		for _, lvl := range append([]float64{0}, Levels...) {
			candidates = append(candidates, Action{Mode: mode, AbsorbW: lvl})
		}
	}
	best, bestCost := chosen, math.Inf(1)
	for _, a := range candidates {
		a.Car, a.Miner, a.PWForce = chosen.Car, chosen.Miner, chosen.PWForce
		if _, af := Step(s.p, st, a, x.Slot); math.Abs(af.MP2W-f.MP2W) > 1 || math.Abs(af.CarWh-f.CarWh) > 1 {
			continue // behaves differently in the slot itself
		}
		if bd, _ := s.evaluate(t, flipped, st, r, a); bd.Total() < bestCost-1e-9 {
			best, bestCost = a, bd.Total()
		}
	}
	return best
}

// explainMiner compares the plan's first miner decision with the best other
// mode there, both rolled to the end of the plan.
func (s *solver) explainMiner(steps []PlanStep, r running) *MinerChoice {
	for i, step := range steps {
		x := s.h[i]
		if !x.MinerDecision || x.GridDown {
			r = after(step.Action)
			continue
		}
		_, byMiner := s.best(i, step.State, r)
		alt := scored{score: math.Inf(1)}
		for mi, b := range byMiner {
			if Miner(mi) != step.Action.Miner && b.score < alt.score {
				alt = b
			}
		}
		if math.IsInf(alt.score, 1) {
			return nil
		}
		altAction := s.counterpart(i, step.State, r, alt.Action)
		return &MinerChoice{
			Start:  step.Start,
			Chosen: s.sum(steps[i:]),
			Alt:    s.sum(s.roll(i, step.State, r, altAction)),
		}
	}
	return nil
}

// sum totals steps by term, with Future as minus the value stored at the end.
func (s *solver) sum(steps []PlanStep) Breakdown {
	var b Breakdown
	for _, st := range steps {
		c := st.Cost
		b.Import += c.Import
		b.Export += c.Export
		b.Car += c.Car
		b.Mining += c.Mining
		b.PWWear += c.PWWear
		b.Unserved += c.Unserved
		b.Miner += c.Miner
		b.CarStop += c.CarStop
	}
	if len(steps) > 0 {
		b.Action = steps[0].Action
		last := steps[len(steps)-1]
		end, _ := Step(s.p, last.State, last.Action, s.h[len(s.h)-1].Slot)
		b.Future = -s.terminal(end)
	}
	return b
}

// allowed reports whether a is a choice best would have considered for slot t.
func (s *solver) allowed(t int, st State, r running, a Action) bool {
	x := s.h[t]
	switch {
	case x.GridDown && a.Miner != MinerOff,
		!x.GridDown && !x.MinerDecision && a.Miner != r.miner,
		a.PWForce && (!x.PWPeak || x.GridDown),
		x.PWPeak && r.pw && !a.PWForce && !x.GridDown,
		a.Car != CarOff && (!x.CarPluggedIn || st.CarShortWh <= 0),
		a.Mode == Exact:
		return false
	}
	return true
}

// axis returns grid points from lo to hi inclusive, about step apart.
func axis(lo, hi, step float64) []float64 {
	n := max(1, int(math.Ceil((hi-lo)/step)))
	pts := make([]float64, n+1)
	for i := range pts {
		pts[i] = lo + (hi-lo)*float64(i)/float64(n)
	}
	return pts
}

// carAxis is the car's grid as shortfalls, ascending: where the car is now
// (it only charges up), then fixed SOC points above it up to its limit: A,
// quarters of the way to B, B, half way to full, and full. None below A:
// there it's worth buying from the grid, so it charges whatever else is going
// on, and the car's own point is enough.
func carAxis(p Params, shortWh float64) []float64 {
	a, b := p.CarGridSOC, p.CarSolarSOC
	pts := []float64{0}
	for _, soc := range []float64{(b + 1) / 2, b, a + (b-a)*3/4, a + (b-a)/2, a + (b-a)/4, a} {
		if pt := p.CarLimitWh - soc*p.CarCapacityWh; pt > pts[len(pts)-1]+1 && pt < shortWh-1 {
			pts = append(pts, pt)
		}
	}
	return append(pts, shortWh)
}

// bracketCar is bracket for the car's unevenly spaced grid.
func bracketCar(pts []float64, v float64) (lo, hi int, frac float64) {
	if len(pts) == 1 || v <= pts[0] {
		return 0, 0, 0
	}
	for i := 1; i < len(pts); i++ {
		if v < pts[i] {
			return i - 1, i, (v - pts[i-1]) / (pts[i] - pts[i-1])
		}
	}
	last := len(pts) - 1
	return last, last, 0
}

// bracket returns the grid points either side of v and v's fraction between
// them, clamped to the ends.
func bracket(pts []float64, v float64) (lo, hi int, frac float64) {
	if len(pts) == 1 || v <= pts[0] {
		return 0, 0, 0
	}
	last := len(pts) - 1
	if v >= pts[last] {
		return last, last, 0
	}
	step := (pts[last] - pts[0]) / float64(last)
	lo = min(int((v-pts[0])/step), last-1)
	return lo, lo + 1, (v - pts[lo]) / (pts[lo+1] - pts[lo])
}
