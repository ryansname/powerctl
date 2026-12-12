package planner

import (
	"math"
	"runtime"
	"sync"
	"time"
)

// Weights are the preferences the planner trades off, in dollars. They live in
// HA so they can be tuned by watching the plan.
type Weights struct {
	CarValue   float64 // $/kWh into the car while it is short of target
	PWWear     float64 // $/kWh through PW2, charge and discharge
	// PWHighPen is $/kWh·h PW2 holds above PWHighFrac while the grid is down:
	// off-grid, a full PW2 can't absorb a surplus, and that is what trips
	// things. With the grid up a full PW2 just exports, so it costs nothing.
	PWHighPen  float64
	PWHighFrac float64
	Unserved   float64 // $/kWh of load that goes dark; dwarfs everything else

	// StorageValue is what each kWh left stored at the end of the horizon (B3
	// and PW2 above their floors) is worth. End the horizon far enough out and
	// it stops mattering to the first slot.
	StorageValue float64

	MinerTransition float64 // $ per full Off↔Standard swing, pro rata by watts
	MinerHurdle     float64 // $ the miner must win by at a decision point

	// HoldMargin is how much better than the previous plan's choice the new best
	// must be to replace it for the first slot. Near-ties otherwise flip the
	// choice from one replan to the next.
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
}

// Grid sets the resolution of the state the planner searches over. Values
// between grid points are interpolated.
type Grid struct {
	B3StepWh  float64
	PWStepWh  float64
	CarLevels int
}

// DefaultGrid is fine enough that a 10-min slot spans more than one B3 step
// (coarser, interpolation noise makes the plan jumpy), and coarse
// enough to solve in well under the replanning interval.
var DefaultGrid = Grid{B3StepWh: 500, PWStepWh: 500, CarLevels: 5}

// PlanStep is one slot of the plan, rolled forward from the actual state.
type PlanStep struct {
	Start  time.Time
	Action Action
	State  State // at the start of the slot
	Flows  Flows
	Cost   Breakdown // this slot's cost by term, $; Future unused
}

// Breakdown splits the cost of one choice for the first slot into its terms, in
// dollars (positive = costs money). Future is the cost of the rest of the plan
// from where this choice leaves the batteries.
type Breakdown struct {
	Action                                                       Action
	Import, Export, Car, Mining, PWWear, PWHigh, Unserved, Miner float64
	Future                                                       float64
}

// Total is the full cost of the choice.
func (b Breakdown) Total() float64 {
	return b.Import + b.Export + b.Car + b.Mining + b.PWWear + b.PWHigh + b.Unserved + b.Miner + b.Future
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
	// v[t] is the minimum cost from the start of slot t to the end of the
	// horizon, for every grid state; v[len(h)] is minus the terminal value.
	v [][]float64
}

func (s *solver) idx(b, p, c int, m Miner) int {
	return ((b*len(s.pw)+p)*len(s.car)+c)*3 + int(m)
}

// Solve plans the horizon from s0 with the miner currently in miner0, by
// backward dynamic programming over (B3, PW2, car shortfall, miner mode), then
// rolls the plan forward from the actual state. prev is the previous plan's
// first-slot choice (nil if none), kept unless beaten by w.HoldMargin.
func Solve(p Params, w Weights, g Grid, h []PlanSlot, s0 State, miner0 Miner, prev *Action) Plan {
	s := &solver{
		p:   p,
		w:   w,
		h:   h,
		b3:  axis(p.B3FloorWh, p.B3CapacityWh, g.B3StepWh),
		pw:  axis(p.PWFloorWh, p.PWCapacityWh, g.PWStepWh),
		car: carAxis(s0.CarShortWh, g.CarLevels),
	}
	n := len(s.b3) * len(s.pw) * len(s.car) * 3
	s.v = make([][]float64, len(h)+1)
	s.v[len(h)] = make([]float64, n)
	for b := range s.b3 {
		for q := range s.pw {
			for c := range s.car {
				for m := MinerOff; m <= MinerStandard; m++ {
					s.v[len(h)][s.idx(b, q, c, m)] = -s.terminal(State{B3Wh: s.b3[b], PWWh: s.pw[q]})
				}
			}
		}
	}
	for t := len(h) - 1; t >= 0; t-- {
		s.v[t] = make([]float64, n)
		s.sweep(t)
	}
	return s.rollForward(s0, miner0, prev)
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
							best, _ := s.best(t, st, m)
							s.v[t][s.idx(b, q, c, m)] = best.Total()
						}
					}
				}
			}
		}()
	}
	wg.Wait()
}

// best returns the best choice for slot t from state st with the miner in m,
// and the best for each miner mode it could move to (+Inf where it can't).
// Scores carry the miner hurdle; the Breakdowns don't.
func (s *solver) best(t int, st State, m Miner) (best Breakdown, byMiner [3]scored) {
	x := s.h[t]
	miners := []Miner{m}
	switch {
	case x.GridDown:
		miners = []Miner{MinerOff} // stopped at once, and stays off until a decision point
	case x.MinerDecision:
		miners = []Miner{MinerOff, MinerEco, MinerStandard}
	}
	cars := []bool{false}
	if x.CarPluggedIn && st.CarShortWh > 0 {
		cars = append(cars, true)
	}

	for i := range byMiner {
		byMiner[i].score = math.Inf(1)
	}
	consider := func(a Action) Flows {
		bd, f := s.evaluate(t, x, st, m, a)
		score := bd.Total()
		if a.Miner != MinerOff && x.MinerDecision && !x.GridDown {
			score += s.w.MinerHurdle // a marginal call means off
		}
		if score < byMiner[a.Miner].score { // ties keep the first, so order is preference
			byMiner[a.Miner] = scored{bd, score}
		}
		return f
	}
	for _, mi := range miners {
		for _, car := range cars {
			for _, a := range []Action{{Mode: Fixed}, {Mode: Match}, {Mode: Half}} {
				a.Car, a.Miner = car, mi
				consider(a)
			}
			// A level past what the surplus, the cable or B3 allows is capped to
			// it, so every higher level gives the same result: stop at the first
			// one that is capped.
			for _, lvl := range Levels {
				if f := consider(Action{Mode: Fixed, SetW: lvl, Car: car, Miner: mi}); f.MP2W < lvl-1e-6 {
					break
				}
			}
			for _, lvl := range Levels {
				if f := consider(Action{Mode: Fixed, SetW: -lvl, Car: car, Miner: mi}); f.MP2W > -lvl+1e-6 {
					break
				}
			}
		}
	}
	top := byMiner[miners[0]]
	for _, mi := range miners[1:] {
		if byMiner[mi].score < top.score {
			top = byMiner[mi]
		}
	}
	return top.Breakdown, byMiner
}

type scored struct {
	Breakdown
	score float64
}

// evaluate costs one action for slot t (with inputs x, normally s.h[t]) from
// state st, including the rest of the plan from where it leaves the batteries.
func (s *solver) evaluate(t int, x PlanSlot, st State, m Miner, a Action) (Breakdown, Flows) {
	next, f := Step(s.p, st, a, x.Slot)
	b := s.slotCost(x, st, f)
	b.Action = a
	if a.Miner != m && !x.GridDown {
		b.Miner = s.w.MinerTransition * math.Abs(s.p.MinerW[a.Miner]-s.p.MinerW[m]) / s.p.MinerW[MinerStandard]
	}
	b.Future = s.lookup(t+1, next, a.Miner)
	return b, f
}

func (s *solver) slotCost(x PlanSlot, st State, f Flows) Breakdown {
	hours := s.p.SlotHours
	high := 0.0
	if x.GridDown {
		high = max(0, st.PWWh-s.w.PWHighFrac*s.p.PWCapacityWh) / 1000
	}
	return Breakdown{
		Import:   f.ImportWh / 1000 * x.ImportPrice,
		Export:   -f.ExportWh / 1000 * x.ExportPrice,
		Car:      -f.CarWh / 1000 * s.w.CarValue,
		Mining:   -f.MinerWh / 1000 * x.MiningPrice,
		PWWear:   (f.PWChargeWh + f.PWDischargeWh) / 1000 * s.w.PWWear,
		PWHigh:   high * hours * s.w.PWHighPen,
		Unserved: f.UnservedWh / 1000 * s.w.Unserved,
	}
}

// terminal is the value of the energy left stored at the end of the horizon.
func (s *solver) terminal(st State) float64 {
	stored := (max(0, st.B3Wh-s.p.B3FloorWh) + max(0, st.PWWh-s.p.PWFloorWh)) / 1000
	return stored * s.w.StorageValue
}

// lookup interpolates v[t] at st, multilinear across B3, PW2 and the car.
func (s *solver) lookup(t int, st State, m Miner) float64 {
	b0, b1, fb := bracket(s.b3, st.B3Wh)
	p0, p1, fp := bracket(s.pw, st.PWWh)
	c0, c1, fc := bracket(s.car, st.CarShortWh)
	v := s.v[t]
	at := func(b, p, c int) float64 { return v[s.idx(b, p, c, m)] }
	lerp := func(a, b, f float64) float64 { return a + (b-a)*f }
	return lerp(
		lerp(lerp(at(b0, p0, c0), at(b0, p0, c1), fc), lerp(at(b0, p1, c0), at(b0, p1, c1), fc), fp),
		lerp(lerp(at(b1, p0, c0), at(b1, p0, c1), fc), lerp(at(b1, p1, c0), at(b1, p1, c1), fc), fp),
		fb,
	)
}

// rollForward replays the plan from the actual state, choosing each slot's
// action afresh against the value function rather than snapping to the grid.
func (s *solver) rollForward(st State, m Miner, prev *Action) Plan {
	var plan Plan
	first, _ := s.best(0, st, m)
	if prev != nil && *prev != first.Action && s.allowed(0, st, m, *prev) {
		if held, _ := s.evaluate(0, s.h[0], st, m, *prev); held.Total() <= first.Total()+s.w.HoldMargin {
			plan.Better, first = first, held
			plan.Held = true
		}
	}
	if !plan.Held {
		first.Action = s.counterpart(0, st, m, first.Action)
	}
	plan.Chosen = first
	plan.Idle, _ = s.evaluate(0, s.h[0], st, m, Action{Mode: Fixed, Car: first.Action.Car, Miner: first.Action.Miner})
	plan.Steps = s.roll(0, st, m, first.Action)
	plan.Miner = s.explainMiner(plan.Steps, m)
	return plan
}

// roll plays the plan forward from slot t0 and state st, taking a for slot t0
// and the best choice (with its counterpart) for every slot after.
func (s *solver) roll(t0 int, st State, m Miner, a Action) []PlanStep {
	steps := make([]PlanStep, 0, len(s.h)-t0)
	for t := t0; t < len(s.h); t++ {
		if t > t0 {
			best, _ := s.best(t, st, m)
			a = s.counterpart(t, st, m, best.Action)
		}
		next, f := Step(s.p, st, a, s.h[t].Slot)
		c := s.slotCost(s.h[t], st, f)
		c.Action = a
		if a.Miner != m && !s.h[t].GridDown {
			c.Miner = s.w.MinerTransition * math.Abs(s.p.MinerW[a.Miner]-s.p.MinerW[m]) / s.p.MinerW[MinerStandard]
		}
		steps = append(steps, PlanStep{Start: s.h[t].Start, Action: a, State: st, Flows: f, Cost: c})
		st, m = next, a.Miner
	}
	return steps
}

// counterpart settles the half of a choice that the slot's average can't: a
// slot is either short or in surplus, so every option that behaves the same in
// it ties, though they differ when the gap flips for a moment (a break in the
// cloud, a cloud passing, a load starting). Among those, it picks the one that
// would do best if the gap flipped: in a short slot, a 3.5kW break in the
// cloud; in a surplus slot, a 1kW dip. That settles how much of a surplus Half
// and Match absorb, and whether a charge keeps going or B3 covers the dip.
func (s *solver) counterpart(t int, st State, m Miner, chosen Action) Action {
	x := s.h[t]
	_, f := Step(s.p, st, chosen, x.Slot)
	_, idle := Step(s.p, st, Action{Mode: Fixed, Car: chosen.Car, Miner: chosen.Miner}, x.Slot)
	h := s.p.SlotHours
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
		a.Car, a.Miner = chosen.Car, chosen.Miner
		if _, af := Step(s.p, st, a, x.Slot); math.Abs(af.MP2W-f.MP2W) > 1 {
			continue // behaves differently in the slot itself
		}
		if bd, _ := s.evaluate(t, flipped, st, m, a); bd.Total() < bestCost-1e-9 {
			best, bestCost = a, bd.Total()
		}
	}
	return best
}

// explainMiner compares the plan's first miner decision with the best other
// mode there, both rolled to the end of the plan.
func (s *solver) explainMiner(steps []PlanStep, m Miner) *MinerChoice {
	for i, step := range steps {
		x := s.h[i]
		if !x.MinerDecision || x.GridDown {
			m = step.Action.Miner
			continue
		}
		_, byMiner := s.best(i, step.State, m)
		alt := scored{score: math.Inf(1)}
		for mi, b := range byMiner {
			if Miner(mi) != step.Action.Miner && b.score < alt.score {
				alt = b
			}
		}
		if math.IsInf(alt.score, 1) {
			return nil
		}
		altAction := s.counterpart(i, step.State, m, alt.Action)
		return &MinerChoice{
			Start:  step.Start,
			Chosen: s.sum(steps[i:]),
			Alt:    s.sum(s.roll(i, step.State, m, altAction)),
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
		b.PWHigh += c.PWHigh
		b.Unserved += c.Unserved
		b.Miner += c.Miner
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
func (s *solver) allowed(t int, st State, m Miner, a Action) bool {
	x := s.h[t]
	switch {
	case x.GridDown && a.Miner != MinerOff,
		!x.GridDown && !x.MinerDecision && a.Miner != m,
		a.Car && (!x.CarPluggedIn || st.CarShortWh <= 0),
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

// carAxis spans the car's current shortfall; it can only fall from here.
func carAxis(shortWh float64, levels int) []float64 {
	if shortWh <= 0 || levels < 2 {
		return []float64{max(0, shortWh)}
	}
	return axis(0, shortWh, shortWh/float64(levels-1))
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
