package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// The logs of the engine and of Open S1 are in /tmp, which is memory: the printer has 218 MB for
// everything. The original firmware shortened them once a minute with a helper of its own
// (logmain: gklib.log, heater.log, add_timer_oid.log and others, 1 to 2 MB each). Open S1 ends
// that helper with the rest of the cloud programs, and until 1.1.12 nothing took its place, so the
// logs grew for as long as the printer was on, until it had no memory left to work with.
const (
	logLimit = 2 << 20   // a log that is longer is shortened
	logKeep  = 256 << 10 // to its last part, in <name>.1
	logEvery = time.Minute
)

// reOldLog is a copy that the engine puts aside when its log is full: gklib-2026-12-28T02-55-30.691.log.
// It makes a new one every hour or two of printing and never takes one away.
var reOldLog = regexp.MustCompile(`^(.+)-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d+\.log$`)

// logGap remembers, for a log that was emptied, how long it was then. A writer that does not
// append goes on at its old position: the file then looks as long as before, with a gap in front
// that takes no memory. Only what came after the gap counts.
var (
	logGapMu sync.Mutex
	logGap   = map[string]int64{}
)

// capLogs shortens the logs in dir that have grown over limit, clears away all but the newest of
// the copies the engine puts aside, and returns how much went away. The program that writes a log
// keeps it open, so the file is emptied in place and never replaced.
func capLogs(dir string, limit, keep int64) (freed int64) {
	logGapMu.Lock()
	defer logGapMu.Unlock()
	names, _ := filepath.Glob(filepath.Join(dir, "*.log*"))
	sort.Strings(names)
	newest := map[string]string{} // of the copies, for each log
	for _, path := range names {
		if m := reOldLog.FindStringSubmatch(filepath.Base(path)); m != nil {
			newest[m[1]] = path // the names sort by time
		}
	}
	for _, path := range names {
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		base := filepath.Base(path)
		if m := reOldLog.FindStringSubmatch(strings.TrimSuffix(base, ".1")); m != nil {
			if path != newest[m[1]] { // an older copy, or what 1.1.12 first kept of one
				if err := os.Remove(path); err == nil {
					freed += st.Size()
					log.Printf("[logs] %s (%s) is cleared away", base, sizeText(uint64(st.Size())))
				}
			}
			continue
		}
		if !strings.HasSuffix(base, ".log") {
			continue
		}
		size := st.Size()
		if gap := logGap[path]; gap > 0 {
			if size >= gap && startsWithGap(path) {
				size -= gap
			} else if size > 0 {
				delete(logGap, path) // its writer appends, or the file is a new one
			}
			// An empty file says nothing yet: a writer that was silent since the log was
			// shortened still writes at its old place. Forgetting the gap now made the file
			// look full again, and the part that was kept was overwritten with a few lines.
		}
		if size <= limit {
			continue
		}
		tail, err := readTail(path, keep)
		if err != nil {
			continue
		}
		_ = os.WriteFile(path+".1", tail, 0644)
		if err := os.Truncate(path, 0); err != nil {
			log.Printf("[logs] %s could not be shortened: %v", path, err)
			continue
		}
		logGap[path] = st.Size()
		freed += size - int64(len(tail))
		log.Printf("[logs] %s had %s, its last %s are kept in %s", path, sizeText(uint64(size)), sizeText(uint64(len(tail))), base+".1")
	}
	return freed
}

func startsWithGap(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var b [1]byte
	n, _ := f.Read(b[:])
	return n == 1 && b[0] == 0
}

// readTail reads the last part of a file without reading the rest, from the start of a line. Zero
// bytes are the gap that a shortened file has in front, see capLogs.
func readTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	middle := st.Size() > n
	if middle {
		if _, err := f.Seek(st.Size()-n, io.SeekStart); err != nil {
			return nil, err
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, n))
	if middle && len(b) > 0 && b[0] != 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 && i < len(b)-1 {
			b = b[i+1:]
		}
	}
	return bytes.ReplaceAll(b, []byte{0}, nil), err
}

func startLogCap(ctx context.Context) {
	if runtime.GOOS != "linux" {
		return
	}
	go func() {
		// Once at the start: what is there now, to see afterwards how much it was.
		var list []string
		names, _ := filepath.Glob("/tmp/*.log*")
		for _, p := range names {
			if st, err := os.Stat(p); err == nil {
				list = append(list, filepath.Base(p)+" "+sizeText(uint64(st.Size())))
			}
		}
		log.Printf("[logs] in memory now: %s", strings.Join(list, ", "))
		t := time.NewTicker(logEvery)
		defer t.Stop()
		for {
			capLogs("/tmp", logLimit, logKeep)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}
