package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"time"
)

// More than one ACE Pro. A slot is one number everywhere in Open S1: the ACE's own number times four,
// plus the place in it. People count from 1: the second ACE has the slots 5 to 8.

type aceBox struct {
	ID  int            // as the engine counts, from 0
	Hub map[string]any // what the engine reports about it
}

func aceBoxes(st map[string]any) []aceBox {
	fh, _ := st["filament_hub"].(map[string]any)
	hubs, _ := fh["filament_hubs"].([]any)
	var out []aceBox
	for i, h := range hubs {
		m, _ := h.(map[string]any)
		if m == nil {
			continue
		}
		b := aceBox{ID: i, Hub: m}
		if v, ok := m["id"]; ok {
			b.ID = int(toFloat(v))
		}
		out = append(out, b)
	}
	return out
}

// boxName is how an ACE is called. With one of them nobody needs a number.
func boxName(id, count int) string {
	if count < 2 {
		return "the ACE Pro"
	}
	return fmt.Sprintf("ACE Pro %d", id+1)
}

func slotsOfBox(slots []AceSlot, id int) []AceSlot {
	var out []AceSlot
	for _, s := range slots {
		if s.Index/4 == id {
			out = append(out, s)
		}
	}
	return out
}

func boxDrying(b aceBox) (on bool, target, left float64) {
	d, _ := b.Hub["dryer_status"].(map[string]any)
	state := toString(d["status"])
	return state != "" && state != "stop", toFloat(d["target_temp"]), toFloat(d["remain_time"])
}

// setHubConfig changes a setting of the engine's part for the ACEs, on each of them.
func (s *OpenS1Server) setHubConfig(params map[string]any) (json.RawMessage, error) {
	boxes := aceBoxes(s.klipper.GetStatusSnapshot())
	if len(boxes) == 0 {
		boxes = []aceBox{{ID: 0}}
	}
	var raw json.RawMessage
	var first error
	for _, b := range boxes {
		p := maps.Clone(params)
		p["id"] = b.ID
		got, err := s.klipper.Call("filament_hub/set_config", p, 5*time.Second)
		if err != nil && first == nil {
			first = err
		}
		raw = got
	}
	return raw, first
}
