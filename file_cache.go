package main

import (
	"os"
	"strings"
	"sync"
	"time"
)

// Small files that are read again and again: the printer's configuration for every picture on the
// screen and every answer to the web page, the colours of the running print. Reading and parsing
// them each time cost more than drawing the picture, and a read from flash can wait behind an
// upload. smallFiles keeps the last content and only looks at the time and size of the file.

const (
	smallFileMax = 1 << 20
	// A file that was changed this recently can change again without a new time on it, so it is
	// read every time until it is older.
	racyWindow = 2 * time.Second
)

type smallFile struct {
	text    string
	mod     time.Time
	size    int64
	settled bool
	memo    map[string]any // parsed forms of text
}

type smallFileCache struct {
	mu    sync.Mutex
	files map[string]*smallFile
	reads int // for tests
}

var smallFiles = &smallFileCache{files: map[string]*smallFile{}}

// get returns the file, or nil when it cannot be read.
func (c *smallFileCache) get(path string) *smallFile {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() || st.Size() > smallFileMax {
		c.forget(path)
		return nil
	}
	c.mu.Lock()
	f := c.files[path]
	c.mu.Unlock()
	if f != nil && f.settled && f.size == st.Size() && f.mod.Equal(st.ModTime()) {
		return f
	}
	b, err := os.ReadFile(path)
	if err != nil {
		c.forget(path)
		return nil
	}
	f = &smallFile{text: string(b), mod: st.ModTime(), size: st.Size(), memo: map[string]any{}}
	// The size is compared with what was read: a file that grew in between is read again next time.
	// A time in the future is what a printer has whose clock started behind: it has no battery,
	// and only a browser sets it. Such a file would otherwise be read again for every picture.
	age := time.Since(st.ModTime())
	f.settled = int64(len(b)) == st.Size() && (age > racyWindow || age < 0)
	c.mu.Lock()
	if len(c.files) > 32 {
		c.files = map[string]*smallFile{}
	}
	c.files[path] = f
	c.reads++
	c.mu.Unlock()
	return f
}

func (c *smallFileCache) text(path string) (string, bool) {
	f := c.get(path)
	if f == nil {
		return "", false
	}
	return f.text, true
}

// parsed returns what parse makes of the file, worked out once for each content. The result is
// shared: callers must not change it. ok is false when the file cannot be read.
func (c *smallFileCache) parsed(path, key string, parse func(text string) any) (v any, ok bool) {
	f := c.get(path)
	if f == nil {
		return nil, false
	}
	c.mu.Lock()
	v, done := f.memo[key]
	c.mu.Unlock()
	if done {
		return v, true
	}
	v = parse(f.text)
	c.mu.Lock()
	f.memo[key] = v
	c.mu.Unlock()
	return v, true
}

// forget is called by whatever writes a file, so that the next reader sees it at once.
func (c *smallFileCache) forget(path string) {
	c.mu.Lock()
	delete(c.files, path)
	c.mu.Unlock()
}

// cfgSection returns one section of a configuration file. The map is shared and must not be
// changed; it is nil when the file cannot be read.
func cfgSection(path, section string) map[string]string {
	v, _ := smallFiles.parsed(path, "section:"+strings.ToLower(strings.TrimSpace(section)), func(text string) any {
		return parseSectionValues(text, section)
	})
	out, _ := v.(map[string]string)
	return out
}
