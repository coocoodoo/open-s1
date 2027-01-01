package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// The helper for a clogged nozzle. It goes from the easy to the hard: push hot, a needle from below,
// a cold pull. The printer heats, pushes and cools; the hands of the user do the rest.
//
// All of it is one task, from the first question to the last: while somebody has a hand in the
// printer, no print can start. The printer only moves after a press on a button that says so, and
// when nobody answers for a while the heaters go off.

const (
	unclogY      = 20.0  // mm: the nozzle comes to the front, where hands reach it
	unclogRoom   = 120.0 // mm between nozzle and plate
	pullCold     = 90.0  // °C at which PLA is firm and still comes loose from the walls
	pullWarmer   = 10.0  // °C more each time it does not come out
	pullWarmest  = 130.0
	unclogPush   = 30 // mm at a time
	unclogTries  = 3  // cold pulls that are offered before a new nozzle is the better idea
	unclogSlowly = 120
)

var (
	unclogPatience = 20 * time.Minute // for an answer
	coolTimeout    = 15 * time.Minute
)

var errUnclogLeft = errors.New("nobody answered, so the printer stopped and switched the heaters off. Start again whenever you like")

type unclogStep struct {
	ID      int      `json:"id"`
	Title   string   `json:"title"`
	Text    []string `json:"text"`
	Buttons []string `json:"buttons"`
	Hot     bool     `json:"hot"` // the nozzle burns
}

type unclogGuide struct {
	mu      sync.Mutex
	active  bool
	last    int
	step    *unclogStep // nil while the printer works
	answers chan int
}

func (g *unclogGuide) on() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func (g *unclogGuide) now() (active bool, step *unclogStep) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.step
}

// answer presses a button of the step that is shown.
func (g *unclogGuide) answer(id, button int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.step == nil || g.step.ID != id || button < 0 || button >= len(g.step.Buttons) {
		return errors.New("this step is over already")
	}
	g.step = nil
	g.answers <- button // has room for the one answer of a step
	return nil
}

// ask shows a step and waits for a button.
func (s *OpenS1Server) askUnclog(step unclogStep) (int, error) {
	g := &s.guide
	if err := s.prep.setStage("Waiting for you: " + step.Title); err != nil {
		return 0, err
	}
	g.mu.Lock()
	g.last++
	step.ID = g.last
	g.step = &step
	g.mu.Unlock()
	TriggerBuzzer(80)
	if a := s.touch.Load(); a != nil {
		a.requestRedraw()
	}
	defer func() {
		g.mu.Lock()
		g.step = nil
		g.mu.Unlock()
	}()
	for end := time.Now().Add(unclogPatience); time.Now().Before(end); {
		select {
		case n := <-g.answers:
			return n, nil
		case <-time.After(prepPollInterval / 5):
			if s.prep.isCancelled() {
				return 0, errPrepCancelled
			}
		}
	}
	return 0, errUnclogLeft
}

// hotFor melts what the clog is made of, some degrees above its usual temperature.
func hotFor(kind string) float64 {
	usual, _ := usualTemps(kind)
	return min(usual+20, 280)
}

// startUnclog begins the helper. kind is the filament that was printed last.
func (s *OpenS1Server) startUnclog(kind string) error {
	return s.runTask("Unclogging the nozzle", "Getting ready", true, func() (string, error) {
		g := &s.guide
		g.mu.Lock()
		g.active, g.step, g.answers = true, nil, make(chan int, 1)
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.active, g.step = false, nil
			g.mu.Unlock()
			_ = s.klipper.RunGcode("M104 S0\nM107") // however it ends
		}()
		return s.unclog(hotFor(kind))
	})
}

// run is one thing the printer does by itself.
func (s *OpenS1Server) unclogRun(stage, script string) error {
	if err := s.prep.setStage(stage); err != nil {
		return err
	}
	if err := s.klipper.RunGcode(script); err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

// pushFilament heats again first: the engine switches the heater off by itself when a step takes the
// user more than ten minutes.
func (s *OpenS1Server) pushFilament(hot float64, mm int) error {
	if err := s.heatNozzle(hot); err != nil {
		return err
	}
	return s.unclogRun("Pushing filament through the nozzle", fmt.Sprintf("SAVE_GCODE_STATE NAME=opens1_unclog\nM83\nG1 E%d F%d\nM400\nRESTORE_GCODE_STATE NAME=opens1_unclog", mm, unclogSlowly))
}

// coolNozzle waits until the nozzle is as cold as that, with the fan's help.
func (s *OpenS1Server) coolNozzle(to float64) error {
	if err := s.klipper.RunGcode(fmt.Sprintf("M104 S%.0f\nM106 S255", to)); err != nil {
		return errors.New(ExplainEngineError(err))
	}
	defer func() { _ = s.klipper.RunGcode("M107") }()
	for end := time.Now().Add(coolTimeout); ; time.Sleep(prepPollInterval) {
		ext, _ := s.poll()["extruder"].(map[string]any)
		now := toFloat(ext["temperature"])
		if err := s.prep.setStage(fmt.Sprintf("Cooling the nozzle to %.0f°C, now %.0f°C", to, now)); err != nil {
			return err
		}
		if now <= to+2 {
			return nil
		}
		if time.Now().After(end) {
			return errors.New("the nozzle does not cool down")
		}
	}
}

func (s *OpenS1Server) unclog(hot float64) (string, error) {
	const free = "Filament flows through the nozzle again."
	burns := fmt.Sprintf("The nozzle has %.0f°C. Do not touch it or the metal around it.", hot)

	if _, err := s.askUnclog(unclogStep{Title: "Before you start", Buttons: []string{"Hands are out, begin"}, Text: []string{
		"Take the print off the plate. The plate itself stays in.",
		"The printer now homes, brings the nozzle to the front and heats it. The fan can be loud.",
	}}); err != nil {
		return "", err
	}
	if err := s.unclogRun("Bringing the nozzle to the front", fmt.Sprintf("G28\nG90\nG1 Z%.0f F900\nG1 X%.0f Y%.0f F6000\nM400", unclogRoom, homeX, unclogY)); err != nil {
		return "", err
	}
	if err := s.heatNozzle(hot); err != nil {
		return "", err
	}

	// push presses filament through and asks what came out.
	push := func() (flows bool, err error) {
		if err := s.pushFilament(hot, unclogPush); err != nil {
			return false, err
		}
		for {
			n, err := s.askUnclog(unclogStep{Title: "Look at the nozzle", Hot: true, Buttons: []string{"Yes, it flows", "Little or nothing", "Push again"}, Text: []string{
				fmt.Sprintf("The printer has pushed %d mm of filament. Did plastic come out, straight down and evenly?", unclogPush),
				"A thin thread that curls up at once means it is still partly blocked.",
			}})
			if err != nil || n != 2 {
				return n == 0, err
			}
			if err := s.pushFilament(hot, unclogPush); err != nil {
				return false, err
			}
		}
	}

	// 1. Hot, with what is in it. Without filament in the head there is nothing to push.
	if present, known := inToolhead(s.poll()); present || !known {
		if flows, err := push(); err != nil || flows {
			return "It was only a small plug. " + free, err
		}
	}

	// 2. A needle from below.
	n, err := s.askUnclog(unclogStep{Title: "A needle from below", Hot: true, Buttons: []string{"Done, hands are out", "I have no needle"}, Text: []string{
		burns,
		"Push the thin cleaning needle from the printer's tools into the hole of the nozzle, from below, about 1 cm. Do it a few times. Use pliers or a glove.",
	}})
	if err != nil {
		return "", err
	}
	if n == 0 {
		if present, known := inToolhead(s.poll()); present || !known {
			if flows, err := push(); err != nil || flows {
				return "The needle did it. " + free, err
			}
		}
	}

	// 3. The cold pull.
	if _, _, hub := hubState(s.poll()); hub != nil {
		if err := s.emptyToolhead(); err != nil {
			if errors.Is(err, errPrepCancelled) {
				return "", err
			}
			if _, err := s.askUnclog(unclogStep{Title: "Take the filament out", Hot: true, Buttons: []string{"It is out"}, Text: []string{
				"The ACE Pro could not pull the filament back.",
				"Pull it out of the top of the print head by hand while the nozzle is hot.",
			}}); err != nil {
				return "", err
			}
		}
	}
	if _, err := s.askUnclog(unclogStep{Title: "Take the tube off", Hot: true, Buttons: []string{"The tube is off"}, Text: []string{
		"On top of the print head: press the ring around the white tube down and pull the tube out.",
		"Get a straight piece of PLA, about 30 cm long, best in a light colour. Cut its end off at a right angle.",
	}}); err != nil {
		return "", err
	}
	for try := 1; ; try++ {
		if err := s.heatNozzle(hot); err != nil {
			return "", err
		}
		if _, err := s.askUnclog(unclogStep{Title: "Put the PLA in", Hot: true, Buttons: []string{"It is in, push"}, Text: []string{
			"Push the piece of PLA into the hole on top of the print head until it stops, and keep pressing lightly.",
			"The printer then takes it in and presses it into the nozzle. Keep your fingers away from the nozzle.",
		}}); err != nil {
			return "", err
		}
		for again := true; again; {
			if err := s.pushFilament(hot, 2*unclogPush); err != nil {
				return "", err
			}
			n, err := s.askUnclog(unclogStep{Title: "Is the PLA in the nozzle?", Hot: true, Buttons: []string{"Yes, cool it down", "No, push again"}, Text: []string{
				"The printer should have pulled the PLA in by about 6 cm. A little plastic at the nozzle is enough, none at all is fine too.",
				"Now it cools down, so that the PLA grips the dirt. That takes some minutes, and the fan is loud.",
			}})
			if err != nil {
				return "", err
			}
			again = n == 1
		}
		for to := pullCold; ; to = min(to+pullWarmer, pullWarmest) {
			if to == pullCold {
				err = s.coolNozzle(to)
			} else {
				err = s.heatNozzle(to)
			}
			if err != nil {
				return "", err
			}
			// The motor would hold the filament. X and Y stay on, so that the head keeps its place.
			if err := s.unclogRun("Letting go of the filament", "SET_STEPPER_ENABLE STEPPER=extruder ENABLE=0"); err != nil {
				if err := s.unclogRun("Letting go of the filament", "M84"); err != nil {
					return "", err
				}
			}
			n, err := s.askUnclog(unclogStep{Title: "Pull it out", Buttons: []string{"It came out", "It does not move"}, Text: []string{
				fmt.Sprintf("The nozzle has %.0f°C. That still hurts, so stay away from it.", to),
				"Hold the print head with one hand and pull the PLA up and out with the other, firmly and in one go.",
			}})
			if err != nil {
				return "", err
			}
			if n == 0 {
				break
			}
			if to >= pullWarmest {
				if err := s.heatNozzle(hot); err != nil {
					return "", err
				}
				if _, err := s.askUnclog(unclogStep{Title: "Pull it out hot", Hot: true, Buttons: []string{"It is out"}, Text: []string{
					"It holds too well. The nozzle is hot again: pull the PLA out now. This was not a cold pull, so another one follows.",
				}}); err != nil {
					return "", err
				}
				break
			}
		}
		text := []string{
			"A good tip has the shape of the inside of the nozzle: a cone with a thin point.",
			"Dark spots or crumbs on it are the clog. Pull once more until the tip comes out clean.",
		}
		if try >= unclogTries {
			text = append(text, fmt.Sprintf("That was pull number %d. If it is still blocked, a new nozzle is the better way.", try))
		}
		n, err := s.askUnclog(unclogStep{Title: "Look at the tip", Buttons: []string{"Clean, finish", "Once more"}, Text: text})
		if err != nil {
			return "", err
		}
		if n == 0 {
			break
		}
	}
	if err := s.klipper.RunGcode("M104 S0"); err != nil {
		return "", errors.New(ExplainEngineError(err))
	}
	if _, err := s.askUnclog(unclogStep{Title: "Put the tube back", Buttons: []string{"Done"}, Text: []string{
		"Push the white tube into the print head until it stops. Pull at it: it must hold.",
		"Then load a filament and see whether it flows.",
	}}); err != nil {
		return "", err
	}
	return "The tip came out clean. Load a filament now: it should flow straight down and evenly.", nil
}

func (s *OpenS1Server) registerUnclogRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/unclog", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Action   string `json:"action"` // start, answer or stop
				Material string `json:"material"`
				ID       int    `json:"id"`
				Button   int    `json:"button"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			var err error
			switch body.Action {
			case "start":
				err = s.startUnclog(nonEmpty(body.Material, "PLA"))
			case "answer":
				err = s.guide.answer(body.ID, body.Button)
			case "stop":
				if s.guide.on() {
					err = s.cancelPrint()
				}
			default:
				err = errors.New("unknown action")
			}
			if err != nil {
				s.writeError(w, http.StatusConflict, sentence(err.Error()))
				return
			}
		}
		active, step := s.guide.now()
		out := map[string]any{"active": active, "step": step}
		if active && step == nil {
			out["stage"] = toString(s.prep.snapshot()["stage"])
		}
		s.writeJSON(w, http.StatusOK, out)
	})
}
