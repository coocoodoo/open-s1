// Saved values kept in a second file next to the printer config
//
// # Copyright (C) 2026  Open S1 contributors
//
// This file may be distributed under the terms of the GNU GPLv3 license.
package project

import (
	"encoding/json"
	"fmt"
	"k3c/common/logger"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// The Kobra S1's stock firmware does not write calibration results (bed
// maps, Z offset and the like) into printer.cfg the way Klipper does.  It
// keeps them in "printer_mutable.cfg" next to it and leaves printer.cfg
// alone.  With USE_MUTABLE_CONFIG set in the environment (the printer's own
// start scripts set it) this engine does the same:
//
//   - at start the file's values are read on top of printer.cfg, and where
//     both name an option the saved value counts;
//   - every value a command saves is written to that file at once;
//   - SAVE_CONFIG writes nothing into printer.cfg and does not restart.
//
// The file is a JSON object {"section": {"option": value}}.  A file in
// config syntax is read too and then written back in config syntax.

const mutable_config_name = "printer_mutable.cfg"

type mutableConfig struct {
	path string
	// doc holds the file as it was read, so entries this engine knows
	// nothing about, and the types of their values, survive a save.
	doc     map[string]map[string]interface{}
	as_text bool
}

// mutable_config_path returns the file to use, or "" when the engine is to
// behave like Klipper and keep saved values inside the config file.
func mutable_config_path(config_file string) string {
	if path := strings.TrimSpace(os.Getenv("MUTABLE_CONFIG_FILE")); path != "" {
		return path
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("USE_MUTABLE_CONFIG"))) {
	case "", "0", "false", "no", "off":
		return ""
	}
	return filepath.Join(filepath.Dir(config_file), mutable_config_name)
}

func load_mutable_config(path string) (*mutableConfig, error) {
	m := &mutableConfig{path: path, doc: map[string]map[string]interface{}{}}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(strings.TrimPrefix(string(raw), "\ufeff"))
	if text == "" {
		return m, nil
	}
	if strings.HasPrefix(text, "{") {
		doc := map[string]map[string]interface{}{}
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return nil, fmt.Errorf("%s is not valid JSON: %v", path, err)
		}
		for section, options := range doc {
			if options == nil {
				doc[section] = map[string]interface{}{}
			}
		}
		m.doc = doc
		return m, nil
	}
	m.as_text = true
	m.doc = parse_mutable_text(text)
	return m, nil
}

// parse_mutable_text reads config syntax: "[section]", "option: value" or
// "option = value", and indented lines that continue the value above.
func parse_mutable_text(text string) map[string]map[string]interface{} {
	doc := map[string]map[string]interface{}{}
	section, option := "", ""
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		bare := strings.TrimSpace(line)
		if bare == "" || bare[0] == '#' || bare[0] == ';' {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			if section != "" && option != "" {
				doc[section][option] = doc[section][option].(string) + "\n" + bare
			}
			continue
		}
		if bare[0] == '[' && strings.HasSuffix(bare, "]") {
			section, option = strings.TrimSpace(bare[1:len(bare)-1]), ""
			if doc[section] == nil {
				doc[section] = map[string]interface{}{}
			}
			continue
		}
		pos := strings.IndexAny(bare, ":=")
		if pos <= 0 || section == "" {
			continue
		}
		option = strings.TrimSpace(bare[:pos])
		doc[section][option] = strings.TrimSpace(bare[pos+1:])
	}
	return doc
}

// mutable_value_text turns a value of the file into the text a config
// option would hold.  A list becomes "a, b, c"; a list of lists becomes
// one such line per inner list, which is how a bed map's points are written.
func mutable_value_text(v interface{}) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case []interface{}:
		nested := false
		for _, item := range t {
			if _, ok := item.([]interface{}); ok {
				nested = true
				break
			}
		}
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, mutable_value_text(item))
		}
		if nested {
			return "\n" + strings.Join(parts, "\n")
		}
		return strings.Join(parts, ", ")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// config_text gives the file's values in config syntax.
func (m *mutableConfig) config_text() string {
	sections := make([]string, 0, len(m.doc))
	for section := range m.doc {
		sections = append(sections, section)
	}
	sort.Strings(sections)
	var b strings.Builder
	for _, section := range sections {
		b.WriteString("[" + section + "]\n")
		options := make([]string, 0, len(m.doc[section]))
		for option := range m.doc[section] {
			options = append(options, option)
		}
		sort.Strings(options)
		for _, option := range options {
			lines := strings.Split(strings.ReplaceAll(mutable_value_text(m.doc[section][option]), "\r\n", "\n"), "\n")
			if len(lines) == 1 {
				b.WriteString(option + " = " + strings.TrimSpace(lines[0]) + "\n")
				continue
			}
			// The config reader takes further lines only when the first one is empty: the bed map
			// the stock program saves has its first row on the first line, and all rows but that
			// one were dropped, so the saved map could not be loaded.
			b.WriteString(option + " =\n")
			for _, line := range lines {
				if line = strings.TrimSpace(line); line != "" {
					b.WriteString("  " + line + "\n")
				}
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (m *mutableConfig) set(section, option, val string) {
	if m.doc[section] == nil {
		m.doc[section] = map[string]interface{}{}
	}
	m.doc[section][option] = val
}

func (m *mutableConfig) remove_section(section string) bool {
	if _, ok := m.doc[section]; !ok {
		return false
	}
	delete(m.doc, section)
	return true
}

// save writes the file through a temporary one, so a power cut leaves
// either the old file or the new one.
func (m *mutableConfig) save() error {
	var data []byte
	if m.as_text {
		data = []byte(m.config_text())
	} else {
		var err error
		data, err = json.MarshalIndent(m.doc, "", "    ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
	}
	tmp := m.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, m.path)
}

// read_mutable_config is the mutable-file half of Read_main_config: it
// returns the regular config text with every option the file also names
// commented out, and the file's values as config text.
func (self *PrinterConfig) read_mutable_config(regular_data, filename string) (string, string) {
	m, err := load_mutable_config(self.mutable.path)
	if err != nil {
		// A file that cannot be read is not replaced by an empty one:
		// that would throw the printer's calibration away.
		panic(fmt.Sprintf("Unable to read saved values: %v", err))
	}
	m.path = self.mutable.path
	self.mutable = m
	mutable_data := m.config_text()
	mutable_config := self._build_config_wrapper(mutable_data, filename)
	regular_data = self._strip_duplicates(regular_data, mutable_config)
	logger.Infof("saved values: %d section(s) from %s", len(m.doc), m.path)
	return regular_data, mutable_data
}

func (self *PrinterConfig) save_mutable_config() error {
	if err := self.mutable.save(); err != nil {
		logger.Errorf("Unable to write saved values to %s: %v", self.mutable.path, err)
		return err
	}
	return nil
}
