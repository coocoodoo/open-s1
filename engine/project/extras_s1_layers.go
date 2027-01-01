package project

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Layers of a print file: which one is being printed, how many there are, and
// a pause in front of a chosen one.  Slicers mark every layer with a comment.
//
// The pause comes from between two lines of the file, so the layer before is
// finished and nothing of the new one is printed.  Files can carry pauses of
// their own as well; they are written in a handful of ways.

// layer_mark is a line that opens a new layer.
func layer_mark(line string) bool {
	return len(line) > 6 && line[0] == ';' && (strings.HasPrefix(line, ";LAYER_CHANGE") || strings.HasPrefix(line, "; CHANGE_LAYER") ||
		strings.HasPrefix(line, ";LAYER:"))
}

var layer_total_words = regexp.MustCompile(`(?mi)^; ?(?:total layer number: *|total_layer_number *= *|layer_count:? *|total layers count *= *)(\d+)`)

// layer_total looks for the number of layers at both ends of the file; 0
// when the slicer does not say.
func layer_total(f *os.File, size int64) int {
	const part = 64 * 1024
	for _, at := range []int64{0, size - part} {
		if at < 0 {
			continue
		}
		buf := make([]byte, part)
		n, err := f.ReadAt(buf, at)
		if err != nil && err != io.EOF {
			return 0
		}
		if m := layer_total_words.FindSubmatch(buf[:n]); m != nil {
			total, _ := strconv.Atoi(string(m[1]))
			return total
		}
	}
	return 0
}

// file_pause says whether a line of a print file asks for a pause.
func file_pause(line string) bool {
	if i := strings.IndexByte(line, ';'); i >= 0 {
		if strings.HasPrefix(line, ";OPENS1_PAUSE") {
			return true
		}
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	switch strings.ToUpper(fields[0]) {
	case "PAUSE", "M600", "M601", "M0", "M1", "M226":
		return true
	}
	return false
}

// note_layer looks at a line of the file before it is carried out, and gives
// the line to run in its place.
func (self *VirtualSD) note_layer(line string) string {
	if layer_mark(line) {
		self.currLayer++
		if self.layerCount > 0 && self.currLayer > self.layerCount {
			self.currLayer = self.layerCount
		}
		if self.pause_layers[self.currLayer] {
			delete(self.pause_layers, self.currLayer)
			self.Gcode.Respond_info(fmt.Sprintf("Pausing before layer %d", self.currLayer), true)
			return "PAUSE"
		}
		return line
	}
	if len(line) > 1 && line[0] == 'G' && strings.HasSuffix(line, ";OPENS1_WAIT") {
		return "" // Open S1 puts it behind a pause mark for an engine that has to be paused from outside
	}
	if len(line) > 1 && (line[0] == 'M' || line[0] == 'P' || line[0] == 'm' || line[0] == 'p' || line[0] == ';') && file_pause(line) {
		return "PAUSE"
	}
	return line
}

// handle_pause_at takes the layers to pause in front of, all of them anew:
// {"layers": [5, 12]}.  It is a request and not a command, because commands
// wait in line while the printer heats up for a print.
func (self *VirtualSD) handle_pause_at(web_request *WebRequest) (interface{}, error) {
	list, _ := web_request.params["layers"].([]interface{})
	layers := map[int]bool{}
	for _, v := range list {
		if n := int(hub_num(v)); n > self.currLayer {
			layers[n] = true
		}
	}
	self.pause_layers = layers
	web_request.Send(map[string]interface{}{"layers": self.pause_list()})
	return nil, nil
}

func (self *VirtualSD) pause_list() []int {
	out := []int{}
	for n := range self.pause_layers {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}
