package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Everything Open S1 has learned and was told, in one file: settings, the calibration of each
// filament, what is in the slots and how much is left, the counters and the list of prints.
//
// What only fits this one printer at this moment stays out: the bed map and the vibration
// measurement are taken anew before the next print. Secrets stay out as well: the password of the
// web page, the token for messages and the Wi-Fi are not in the file, so it can be kept anywhere.

const (
	backupVersion = 1
	backupLargest = 4 << 20
)

type backupFile struct {
	Format    int                     `json:"open_s1_backup"`
	Version   string                  `json:"version"` // of Open S1
	Made      int64                   `json:"made"`
	Settings  json.RawMessage         `json:"settings,omitempty"`
	Filaments map[string]*FilamentCal `json:"filaments,omitempty"`
	Accel     int                     `json:"outer_accel,omitempty"`
	Slots     map[string]slotNote     `json:"slots,omitempty"`
	Spools    map[string]float64      `json:"spools,omitempty"`
	Messages  *NotifyConfig           `json:"messages,omitempty"`
	Counters  *PrinterLifetimeStats   `json:"counters,omitempty"`
	Prints    []HistoryJob            `json:"prints,omitempty"`
	Theme     string                  `json:"theme,omitempty"`
}

func (s *OpenS1Server) makeBackup() backupFile {
	settings, _ := json.Marshal(s.settings.Get())
	b := backupFile{Format: backupVersion, Version: OpenS1Version, Made: time.Now().Unix(), Settings: settings, Spools: s.spools.all(), Theme: GetThemeMode()}
	if s.cal != nil {
		s.cal.mu.Lock()
		b.Filaments, b.Accel = map[string]*FilamentCal{}, s.cal.data.OuterAccel
		for k, f := range s.cal.data.Filaments {
			c := *f
			b.Filaments[k] = &c
		}
		s.cal.mu.Unlock()
	}
	if s.slots != nil {
		s.slots.mu.Lock()
		b.Slots = map[string]slotNote{}
		for k, n := range s.slots.data.Slots {
			b.Slots[k] = n
		}
		s.slots.mu.Unlock()
	}
	if s.notify != nil {
		c := s.notify.config()
		c.Token, c.Cert = "", ""
		b.Messages = &c
	}
	if s.hms != nil {
		s.hms.mu.RLock()
		c := s.hms.stats
		c.LastServiceHours = map[string]float64{}
		for k, v := range s.hms.stats.LastServiceHours {
			c.LastServiceHours[k] = v
		}
		s.hms.mu.RUnlock()
		b.Counters = &c
	}
	if s.history != nil {
		s.history.mu.Lock()
		for _, j := range s.history.jobs {
			if j.Status != "in_progress" {
				j.Picture, j.Exists = false, false
				b.Prints = append(b.Prints, j)
			}
		}
		s.history.mu.Unlock()
	}
	return b
}

func readBackup(raw []byte) (*backupFile, error) {
	var b backupFile
	if err := json.Unmarshal(raw, &b); err != nil || b.Format == 0 {
		return nil, errors.New("this is not a backup of Open S1")
	}
	if b.Format > backupVersion {
		return nil, fmt.Errorf("this backup is from Open S1 %s. Update Open S1 first", b.Version)
	}
	if len(b.Settings) > 0 {
		var check OpenS1Settings
		if err := json.Unmarshal(b.Settings, &check); err != nil {
			return nil, errors.New("the settings in this backup cannot be read")
		}
	}
	for k, f := range b.Filaments {
		if f == nil || f.K < 0 || f.K > 1 || f.Flow != 0 && (f.Flow < 0.5 || f.Flow > 1.5) || f.Nozzle < 0 || f.Nozzle > 2 || f.Temp < 0 || f.Temp > 350 {
			delete(b.Filaments, k)
		}
	}
	for k, n := range b.Slots {
		slot, err := strconv.Atoi(k)
		bad := err != nil || slot < 0 || slot > 15 || len(n.Type) > 24
		for _, v := range n.Color {
			bad = bad || v < 0 || v > 255
		}
		if bad {
			delete(b.Slots, k)
		}
	}
	return &b, nil
}

// contents says what is in a backup, for the question before it is put back.
func (b *backupFile) contents() []string {
	var out []string
	count := func(n int, one, many string) {
		if n == 1 {
			out = append(out, "1 "+one)
		} else if n > 1 {
			out = append(out, fmt.Sprintf("%d %s", n, many))
		}
	}
	if len(b.Settings) > 0 {
		out = append(out, "the settings")
	}
	count(len(b.Filaments), "calibrated filament", "calibrated filaments")
	count(len(b.Slots), "slot", "slots")
	count(len(b.Spools), "spool amount", "spool amounts")
	if b.Counters != nil {
		out = append(out, "the maintenance counters")
	}
	count(len(b.Prints), "print in the list", "prints in the list")
	return out
}

// restore puts a backup back. Each store is changed in memory and saves itself, as with any other
// change, so nothing has to start anew.
func (s *OpenS1Server) restore(b *backupFile) error {
	if why := s.busyReason(); why != "" {
		return errors.New("not now: " + why)
	}
	if len(b.Settings) > 0 {
		var failed error
		s.settings.Update(func(c *OpenS1Settings) {
			next := *c // what the backup does not know stays
			if failed = json.Unmarshal(b.Settings, &next); failed == nil {
				next.repair()
				*c = next
			}
		})
		if failed != nil {
			return failed
		}
	}
	if s.cal != nil && (len(b.Filaments) > 0 || b.Accel > 0) {
		s.cal.update(func(d *calData) {
			for k, f := range b.Filaments {
				d.Filaments[k] = f
			}
			if b.Accel > 0 {
				d.OuterAccel = b.Accel
			}
		})
	}
	if s.slots != nil && len(b.Slots) > 0 {
		s.slots.mu.Lock()
		for k, n := range b.Slots {
			s.slots.data.Slots[k] = n
		}
		s.slots.data.Engine = "" // whichever engine runs has to be told, see tellSlots
		s.slots.saveLocked()
		s.slots.mu.Unlock()
	}
	keys := make([]string, 0, len(b.Spools))
	for k := range b.Spools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if b.Spools[k] >= 0 && s.spools != nil {
			_ = s.spools.set(k, b.Spools[k]) // an amount that makes no sense is left out
		}
	}
	if s.notify != nil && b.Messages != nil && s.notify.config().Server == "" {
		m := *b.Messages
		m.Token, m.Cert = "", ""
		if err := s.notify.putBack(m); err != nil {
			log.Printf("[backup] messages: %v", err)
		}
	}
	if s.hms != nil && b.Counters != nil {
		s.hms.mu.Lock()
		newer := b.Counters.TotalPrintHours > s.hms.stats.TotalPrintHours // never back to fewer hours
		if newer {
			s.hms.stats = *b.Counters
			if s.hms.stats.LastServiceHours == nil {
				s.hms.stats.LastServiceHours = map[string]float64{}
			}
		}
		s.hms.mu.Unlock()
		if newer {
			s.hms.save()
		}
	}
	if s.history != nil && len(b.Prints) > 0 {
		s.history.putBack(b.Prints)
	}
	if b.Theme == "dark" || b.Theme == "light" {
		SetThemeMode(b.Theme)
	}
	log.Printf("[backup] put back: %s", strings.Join(b.contents(), ", "))
	return nil
}

// putBack takes the settings for messages from a backup, checked like those from the page.
func (n *Notifier) putBack(c NotifyConfig) error {
	off := false
	return n.update(notifyPatch{Service: &c.Service, Server: &c.Server, Topic: &c.Topic, ProblemsOnly: &c.ProblemsOnly,
		FirstLayer: &c.FirstLayer, Picture: &c.Picture, Enabled: &off})
}

// putBack adds the prints of a backup that are not in the list yet.
func (h *HistoryService) putBack(jobs []HistoryJob) {
	h.mu.Lock()
	defer h.mu.Unlock()
	known := map[string]bool{}
	for _, j := range h.jobs {
		known[j.ID] = true
	}
	first := 0
	if h.current {
		first = 1 // the running one stays in front
	}
	rest := append([]HistoryJob{}, h.jobs[first:]...)
	for _, j := range jobs {
		if j.ID == "" || known[j.ID] || strings.ContainsAny(j.ID, `/\.`) || j.Status == "in_progress" {
			continue
		}
		known[j.ID] = true
		j.Picture = false
		rest = append(rest, j)
	}
	sort.SliceStable(rest, func(a, b int) bool { return rest[a].Start > rest[b].Start })
	h.jobs = append(append([]HistoryJob{}, h.jobs[:first]...), rest...)
	h.saveLocked()
}

func (s *OpenS1Server) registerBackupRoutes(mux *http.ServeMux) {
	// GET gives the file. POST with the file puts it back; with ?check=1 it only says what is in it.
	mux.HandleFunc("/opens1/backup", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			raw, err := json.MarshalIndent(s.makeBackup(), "", " ")
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, "The backup could not be made.")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Disposition", `attachment; filename="open-s1-backup.json"`)
			_, _ = w.Write(raw)
		case http.MethodPost:
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, backupLargest))
			if err != nil {
				s.writeError(w, http.StatusBadRequest, "The file is too big for a backup of Open S1.")
				return
			}
			b, err := readBackup(raw)
			if err != nil {
				s.writeError(w, http.StatusBadRequest, sentence(err.Error()))
				return
			}
			if r.URL.Query().Get("check") == "" {
				if err := s.restore(b); err != nil {
					s.writeError(w, http.StatusConflict, sentence(err.Error()))
					return
				}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "contents": b.contents(), "version": b.Version, "made": b.Made})
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
		}
	})
}
