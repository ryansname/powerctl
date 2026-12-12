//go:build simvalidate

// Replays recorded days through the simulation, driving the Multiplus with its
// recorded power, and compares the simulated B3/PW2 SOC and grid flows with what
// actually happened. Input is a CSV of 10-min means pulled from HA history.
// Run: SIM_CSV=val.csv go test -tags simvalidate -run Validate -v ./src/planner/

package planner

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"strconv"
	"testing"
	"time"
)

type record struct {
	t                                 time.Time
	load, solar1, solar2, solar34, b2 float64
	mp2, site, pwp, pwSOC, b3DC       float64
	gridDown                          bool
	complete                          bool // every column the comparison needs is present
}

func readRecords(t *testing.T, path string) []record {
	f, err := os.Open(path) //nolint:gosec // operator-supplied path
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	col := map[string]int{}
	for i, name := range rows[0] {
		col[name] = i
	}
	var out []record
	for _, row := range rows[1:] {
		ts, err := time.Parse(time.RFC3339, row[0])
		if err != nil {
			t.Fatal(err)
		}
		complete := true
		get := func(name string, required bool) float64 {
			v, err := strconv.ParseFloat(row[col[name]], 64)
			if err != nil {
				if required {
					complete = false
				}
				return 0 // offline at night (Primo, Solar 5) or a dead inverter: producing nothing
			}
			return v
		}
		r := record{
			t:       ts.Local(),
			load:    get("load", true),
			solar1:  get("solar1", true),
			solar2:  get("solar2", false),
			solar34: get("solar3", true) + get("solar4", true),
			mp2:     get("mp2", true),
			site:    get("site", true),
			pwp:     get("pwp", true),
			pwSOC:   get("pwsoc", true),
			b3DC:    get("b3dc", true),
		}
		for i := 1; i <= 9; i++ {
			r.b2 -= get(fmt.Sprintf("inv%d", i), false)
		}
		r.gridDown = get("grid", true) < 0.5
		r.complete = complete
		out = append(out, r)
	}
	return out
}

func TestValidateAgainstHistory(t *testing.T) {
	path := os.Getenv("SIM_CSV")
	if path == "" {
		t.Skip("SIM_CSV not set")
	}
	p := DefaultParams(tenMin)
	if os.Getenv("SIM_NO_CABLE_LOSS") != "" {
		p.CableOhms = 0
	}
	p.B3CapacityWh, p.B3FloorWh = 1e9, -1e9
	recs := readRecords(t, path)

	days := map[string][]record{}
	var order []string
	for _, r := range recs {
		d := r.t.Format("2006-01-02")
		if _, ok := days[d]; !ok {
			order = append(order, d)
		}
		days[d] = append(days[d], r)
	}

	var sumB3, sumPWEnd, sumPWMax, sumPWPow, sumImp, sumExp, n float64
	t.Logf("%-10s %6s %6s %6s %7s %7s %13s %13s", "day", "B3kWh", "PWend", "PWmax", "PWpowW", "grid", "import s/a", "export s/a")
	for _, d := range order {
		rs := days[d]
		if len(rs) < 140 {
			continue
		}
		bad := 0
		for _, r := range rs {
			if !r.complete {
				bad++
			}
		}
		if bad > 3 {
			continue
		}

		// B3's SOC reading is unreliable, so B3 is compared on energy against its
		// measured DC power instead, with its limits lifted so they never bind.
		s := State{PWWh: rs[0].pwSOC / 100 * p.PWCapacityWh}
		b3Start := s.B3Wh
		var pwMax, pwPowErr, simImp, simExp, actImp, actExp, b3Act float64
		gridDown := 0
		for i, r := range rs {
			x := Slot{Solar1W: r.solar1, Solar2W: r.solar2, Solar34W: r.solar34, B2W: r.b2, BaseLoadW: r.load, GridDown: r.gridDown}
			next, f := Step(p, s, Action{Mode: Exact, MP2W: r.mp2}, x)
			simPW := (f.PWDischargeWh - f.PWChargeWh) / p.SlotHours
			pwPowErr += math.Abs(simPW - r.pwp)
			simImp += f.ImportWh
			simExp += f.ExportWh
			actImp += max(0, r.site) * p.SlotHours
			actExp += max(0, -r.site) * p.SlotHours
			b3Act += r.b3DC * p.SlotHours
			if r.gridDown {
				gridDown++
			}
			s = next
			if i+1 < len(rs) {
				pwMax = max(pwMax, math.Abs(s.PWWh/p.PWCapacityWh*100-rs[i+1].pwSOC))
			}
		}
		last := rs[len(rs)-1]
		b3Err := (s.B3Wh - b3Start - b3Act) / 1000
		pwErr := s.PWWh/p.PWCapacityWh*100 - last.pwSOC
		pwPowErr /= float64(len(rs))
		t.Logf("%-10s %+6.1f %+6.1f %6.1f %7.0f %7d %6.1f/%-6.1f %6.1f/%-6.1f",
			d, b3Err, pwErr, pwMax, pwPowErr, gridDown, simImp/1000, actImp/1000, simExp/1000, actExp/1000)
		sumB3 += math.Abs(b3Err)
		sumPWEnd += math.Abs(pwErr)
		sumPWMax += pwMax
		sumPWPow += pwPowErr
		sumImp += math.Abs(simImp-actImp) / 1000
		sumExp += math.Abs(simExp-actExp) / 1000
		n++
	}
	t.Logf("%.0f days: mean |B3 energy| %.2fkWh, |PW2 end| %.1fpp, PW2 max drift %.1fpp, PW2 power err %.0fW, |import| %.1fkWh/day, |export| %.1fkWh/day",
		n, sumB3/n, sumPWEnd/n, sumPWMax/n, sumPWPow/n, sumImp/n, sumExp/n)
}
