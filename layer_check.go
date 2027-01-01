package main

import (
	"log"
	"math"
	"strings"
	"sync"
	"time"
)

// The first layer check. The print stops before its second layer, as with any chosen pause; the
// head waits at the back, and the camera has a free look at the plate. When the first layer is
// there, the print goes on by itself. When a good part of it is missing, the print waits and the
// user is told: a print of ten hours that did not stick costs ten hours.

type layerCheck struct {
	mu       sync.Mutex
	file     string
	covered  *cellMap
	touched  *cellMap
	colours  [][3]int
	verdict  *layerVerdict
	checking bool
}

var (
	checkSettles = 4 * time.Second // after the pause, for the head to reach its place
	checkPoll    = time.Second
	checkWaits   = 2 * time.Minute // for the pause
)

func (s *OpenS1Server) takePicture() ([]byte, error) {
	if s.vision != nil && s.vision.snap != nil {
		return s.vision.snap()
	}
	return s.camera.CaptureSnapshot(snapshotWait)
}

// isTestFile: the tests are looked at by the user, pad by pad.
func isTestFile(name string) bool {
	for _, what := range []string{"Flow test ", "First layer test ", "Ghosting test ", "Area trial "} {
		if strings.HasPrefix(name, what) {
			return true
		}
	}
	return false
}

func spoolColours(spools map[int]jobSpool) (out [][3]int) {
	seen := map[[3]int]bool{}
	for _, sp := range spools {
		if !seen[sp.Color] {
			seen[sp.Color] = true
			out = append(out, sp.Color)
		}
	}
	return out
}

// armLayerCheck gets the check ready for a print that starts. It says whether the print has to stop
// before its second layer for it.
func (s *OpenS1Server) armLayerCheck(clean, full string, a *GcodeAnalysis, spools map[int]jobSpool) bool {
	c := &s.layerCheck
	c.mu.Lock()
	c.file, c.covered, c.touched, c.colours, c.verdict = clean, nil, nil, nil, nil
	c.mu.Unlock()
	if !s.settings.Get().FirstLayerCheck || a.FlowTest || ownJob(clean) || isTestFile(clean) {
		return false
	}
	colours := spoolColours(spools)
	if !allColoursSeen(colours) {
		s.prep.note("The first layer is not checked: the camera cannot tell this colour from the plate")
		return false
	}
	covered, touched, err := firstLayerCells(full)
	if err != nil || covered.count() < layerLeast {
		s.prep.note("The first layer is not checked: it is too small for the camera")
		return false
	}
	if _, err := s.takePicture(); err != nil {
		s.prep.note("The first layer is not checked: the camera does not answer")
		return false
	}
	c.mu.Lock()
	c.covered, c.touched, c.colours = covered, touched, colours
	c.mu.Unlock()
	return true
}

func (s *OpenS1Server) layerVerdict(file string) *layerVerdict {
	c := &s.layerCheck
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.verdict == nil || !samePrintFile(c.file, file) {
		return nil
	}
	v := *c.verdict
	return &v
}

func headPlace(st map[string]any) (p [3]float64, ok bool) {
	th, _ := st["toolhead"].(map[string]any)
	pos, _ := th["position"].([]any)
	if len(pos) < 3 {
		return p, false
	}
	for i := range p {
		p[i] = toFloat(pos[i])
	}
	return p, true
}

// checkFirstLayer runs while the print stands before its second layer. stay says that the user
// wanted a pause here as well.
func (s *OpenS1Server) checkFirstLayer(stay bool) {
	c := &s.layerCheck
	c.mu.Lock()
	if c.checking {
		c.mu.Unlock()
		return
	}
	c.checking = true
	covered, touched, colours, file := c.covered, c.touched, c.colours, c.file
	c.mu.Unlock()
	defer func() {
		s.pauses.lookOver()
		c.mu.Lock()
		c.checking = false
		c.mu.Unlock()
	}()

	paused := func() bool { return s.activePrintState() == "paused" }
	if !waitUntil(checkWaits, func() bool { return paused() || s.activePrintState() == "" }) || !paused() {
		return
	}
	s.pauses.setWhy(checkingText)
	if covered == nil { // Open S1 was started anew in the meantime
		file, _ = s.pauses.list()
		if full, _, err := s.safeGcodePath(file); err == nil {
			covered, touched, _ = firstLayerCells(full)
		}
		colours = s.jobStatus().Colors
	}
	time.Sleep(checkSettles)
	var at [3]float64
	for i := 0; i < 20; i++ { // until the head stands still
		now, ok := headPlace(s.poll())
		if ok && i > 0 && math.Hypot(now[0]-at[0], now[1]-at[1]) < 0.01 && math.Abs(now[2]-at[2]) < 0.01 {
			break
		}
		at = now
		time.Sleep(checkPoll)
	}
	v := layerVerdict{Text: "The camera did not answer."}
	if covered == nil {
		v.Text = "The print file could not be read."
	}
	for try := 0; try < 2 && !v.Known && covered != nil; try++ {
		if try > 0 {
			time.Sleep(checkPoll)
		}
		jpg, err := s.takePicture()
		if err != nil {
			continue
		}
		l, err := lookAtPlate(jpg, at[2])
		if err != nil {
			v.Text = sentence(err.Error())
			continue
		}
		v = judgeFirstLayer(l, covered, touched, colours)
	}
	log.Printf("[layer check] %s: %s share %.2f, %d of %d cells seen, %d beside", file, v.Text, v.Share, v.Seen, v.Cells, v.Beside)
	c.mu.Lock()
	c.file, c.verdict = file, &v
	c.mu.Unlock()
	if !paused() {
		return // somebody was faster
	}
	s.pauses.lookOver()
	if v.Known && !v.Good {
		s.pauses.setWhy(v.Text + " Have a look: resume, or stop the print.")
		TriggerBuzzer(350)
		s.notify.push(Notice{Title: "Look at the first layer", Text: plainName(file) + " is paused. " + v.Text, Print: true})
		return
	}
	if stay {
		s.pauses.setWhy("Paused before layer 2, as you asked. " + v.Text)
		s.notify.push(Notice{Title: "The print is paused", Text: plainName(file) + " waits before layer 2, as you asked. " + v.Text, Print: true})
		return
	}
	if err := s.klipper.RunGcode("RESUME"); err != nil {
		log.Printf("[layer check] %v", err)
		s.notices.add(Notice{Title: "The print did not go on by itself", Text: sentence(ExplainEngineError(err)), Print: true})
	}
}
