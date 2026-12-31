package project

import (
	"math"
	"math/rand"
	"testing"
)

// flow_pretend plays the nozzle: the extruder steps between two speeds, the
// melt gives way like a spring and leaves with q = P^(1/n), n = 1 for a
// liquid that does not thin, and the gauge reports late and with noise.
func flow_pretend(k, n, creep, noise, late float64, cycles int) (pos, when, raw []float64, first float64) {
	const segment, sub, accel = flow_segment, 10, 3000.
	fast := flow_speed(0.6)
	slow := fast / flow_ratio
	first = flow_lead / 2
	total := first + 2*segment*float64(cycles) + flow_lead/2
	size := int(total / flow_grid)
	pos = make([]float64, size)
	force := make([]float64, size)
	stiff := k * (fast - slow) / (math.Pow(fast, n) - math.Pow(slow, n))
	have, lag := 0., 0.
	for i := 1; i < size; i++ {
		t := float64(i)*flow_grid - first
		v := 0.
		if t >= 0 && t < 2*segment*float64(cycles) {
			in := math.Mod(t, segment)
			v = slow
			if int(t/segment)%2 == 1 {
				v = fast
			}
			v = math.Min(v, math.Min(accel*in, accel*(segment-in)))
		}
		pos[i] = pos[i-1] + v*flow_grid
		for s := 0; s < sub; s++ {
			have = math.Max(0, have+(v-math.Pow(have/stiff, 1/n))*flow_grid/sub)
		}
		lag += (have - lag) * flow_grid
		force[i] = have + creep*lag
	}
	rng := rand.New(rand.NewSource(3))
	top := 0.
	for _, f := range force {
		top = math.Max(top, f)
	}
	for t := 0.0013; t < total-0.03; t += flow_period {
		when = append(when, t+late)
		raw = append(raw, -123456-60000*(flow_at(force, flow_grid, t)/top+noise*rng.NormFloat64()))
	}
	return
}

func TestFlowFindsPressureAdvance(t *testing.T) {
	for _, c := range []struct{ k, n, creep, noise, within float64 }{
		{0.015, 1, 0, 0.03, 0.05}, {0.030, 1, 0, 0.03, 0.05}, {0.060, 1, 0, 0.03, 0.05},
		// plastic that thins, and heat that creeps into the melt
		{0.015, 0.6, 0.15, 0.03, 0.12}, {0.030, 0.6, 0.15, 0.03, 0.12}, {0.060, 0.6, 0.15, 0.03, 0.12},
		{0.030, 0.4, 0, 0.03, 0.15}, {0.030, 1, 0, 0.12, 0.10},
	} {
		pos, when, raw, first := flow_pretend(c.k, c.n, c.creep, c.noise, 0.003, flow_cycles)
		res, err := flow_analyse(pos, when, raw, first, flow_segment, flow_cycles)
		t.Logf("true %.3f, thinning %.1f, creep %.2f, noise %.2f: %s", c.k, c.n, c.creep, c.noise, res)
		if err != nil {
			t.Fatal(err)
		}
		if why := res.check(); why != "" {
			t.Errorf("refused: %s", why)
		}
		if math.Abs(res.K-c.k) > c.within*c.k {
			t.Errorf("K is %.4f, not %.4f", res.K, c.k)
		}
	}
}

func TestFlowRefusesWhatIsNoMeasurement(t *testing.T) {
	pos, when, raw, first := flow_pretend(0.03, 1, 0, 0.03, 0.003, flow_cycles)
	rng := rand.New(rand.NewSource(5))
	flat := make([]float64, len(raw))
	for i := range flat { // no filament: the gauge hears only itself
		flat[i] = 1000 * rng.NormFloat64()
	}
	if res, err := flow_analyse(pos, when, flat, first, flow_segment, flow_cycles); err == nil && res.check() == "" {
		t.Errorf("noise passed for a measurement: %s", res)
	}
	for i := range flat { // a filament that slips: force without a pattern of steps
		flat[i] = 20000*math.Sin(when[i]*5.3) + 1000*rng.NormFloat64()
	}
	if res, err := flow_analyse(pos, when, flat, first, flow_segment, flow_cycles); err == nil && res.check() == "" {
		t.Errorf("a wave passed for a measurement: %s", res)
	}
	same := make([]float64, len(raw))
	if _, err := flow_analyse(pos, when, same, first, flow_segment, flow_cycles); err == nil {
		t.Error("a dead gauge passed")
	}
	if _, err := flow_analyse(pos, when[:50], raw[:50], first, flow_segment, flow_cycles); err == nil {
		t.Error("fifty readings passed")
	}
}

func TestFlowTimesOfReadings(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	const pace = 0.004
	came := make([]float64, 3000)
	for i := range came {
		came[i] = 10 + float64(i)*pace + 0.001 + 0.002*rng.ExpFloat64()
	}
	when, lost := flow_times(came, pace)
	if lost {
		t.Fatal("nothing was lost")
	}
	for i := range when {
		if off := when[i] - (10 + float64(i)*pace + 0.001); math.Abs(off) > 0.0005 {
			t.Fatalf("reading %d is %.2f ms off", i, off*1000)
		}
	}
	gone := append(append([]float64{}, came[:1200]...), came[1201:]...)
	if _, lost := flow_times(gone, pace); !lost {
		t.Fatal("a lost reading was not noticed")
	}
}
