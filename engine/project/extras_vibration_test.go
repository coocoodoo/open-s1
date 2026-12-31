package project

import (
	"math"
	"math/rand"
	"testing"

	"k3c/common/utils/maths"
)

// ringing is what the sensor in the head measures while the head is shaken
// from low to high frequency on a frame that rings at hz.
func ringing(hz, damping, rate float64) [][]float64 {
	const sub = 8
	rng := rand.New(rand.NewSource(2))
	w := 2 * math.Pi * hz
	dt := 1 / rate / sub
	var out [][]float64
	x, v, u, uv, phase := 0., 0., 0., 0., 0.
	for i := 0; i < int(34*rate)*sub; i++ {
		t := float64(i) * dt
		f := 5 + 4*t // the sweep of the printer's own settings
		phase += 2 * math.Pi * f * dt
		push := 150 * f * math.Copysign(1, math.Sin(phase))
		uv += push * dt
		uv *= 1 - 2*dt // the head comes back to its place
		u += uv * dt
		u *= 1 - 2*dt
		a := w*w*(u-x) + 2*damping*w*(uv-v)
		v += a * dt
		x += v * dt
		if i%sub == 0 {
			out = append(out, []float64{t, a + 60*rng.NormFloat64(), 60 * rng.NormFloat64(), 9800 + 60*rng.NormFloat64()})
		}
	}
	return out
}

type ringing_client struct{ samples [][]float64 }

func (c *ringing_client) Finish_measurements()     {}
func (c *ringing_client) Write_to_file(string)     {}
func (c *ringing_client) Has_valid_samples() bool  { return true }
func (c *ringing_client) Get_samples() [][]float64 { return c.samples }

func TestVibrationFindsWhereTheFrameRings(t *testing.T) {
	for _, hz := range []float64{32, 44, 58} {
		helper := NewShaperCalibrate(nil)
		data := helper.Process_accelerometer_data(&ringing_client{ringing(hz, 0.08, 400)})
		data.Normalize_to_frequencies()
		top := 0
		for i := range data.psd_sum {
			if data.psd_sum[i] > data.psd_sum[top] {
				top = i
			}
		}
		if f := data.freq_bins[top]; math.Abs(f-hz) > 4 {
			t.Errorf("a frame that rings at %.0f Hz has its peak at %.1f Hz", hz, f)
		}
		best, all := helper.find_best_shaper(data, 0)
		t.Logf("%.0f Hz: %s %.1f Hz, left %.1f%%", hz, best.name, best.freq, best.vibrs*100)
		if len(all) != 5 {
			t.Errorf("%d kinds were tried, not 5", len(all))
		}
		if math.Abs(best.freq-hz) > 0.35*hz || best.vibrs > 0.2 {
			t.Errorf("%.0f Hz: the choice is %s at %.1f Hz, with %.0f%% of the ringing left", hz, best.name, best.freq, best.vibrs*100)
		}
	}
}

// A new frequency alone changes neither the number of pulses nor their
// strengths.  It must still count as a change.
func TestShaperNoticesANewFrequency(t *testing.T) {
	p := &InputShaperParams{axis: "x", shaper_type: "mzv", shaper_freq: 60, damping_ratio: 0.1,
		shapers: map[string]func(float64, float64) ([]float64, []float64){}}
	for _, s := range INPUT_SHAPERS {
		p.shapers[s.Name] = s.Init_func
	}
	s := &AxisInputShaper{axis: "x", params: p}
	s.n, s.A, s.T = p.Get_shaper()
	same := NewGCodeCommand(nil, "SET_INPUT_SHAPER", "SET_INPUT_SHAPER SHAPER_FREQ_X=60", map[string]string{"SHAPER_FREQ_X": "60"}, false)
	if s.Update(same) {
		t.Error("the same frequency counts as a change")
	}
	other := NewGCodeCommand(nil, "SET_INPUT_SHAPER", "SET_INPUT_SHAPER SHAPER_FREQ_X=44.2", map[string]string{"SHAPER_FREQ_X": "44.2"}, false)
	before := append([]float64{}, s.T...)
	if !s.Update(other) || s.T[1] == before[1] {
		t.Error("a new frequency was not taken over")
	}
}

func TestMathHelpersOfTheVibrationTest(t *testing.T) {
	x := make([]float64, 256)
	for i := range x {
		x[i] = math.Sin(2 * math.Pi * 50 * float64(i) / 400)
	}
	f := maths.Rfftfreq(256, 1./400)
	if len(f) != 129 || math.Abs(f[128]-200) > 1e-9 {
		t.Fatalf("%d frequencies up to %v", len(f), f[len(f)-1])
	}
}
