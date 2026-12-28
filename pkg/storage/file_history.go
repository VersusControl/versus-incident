package storage

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"slices"
	"time"
)

const (
	// MaxHistoryBytesDefault is the memory the kept incidents may use when
	// storage.file.max_history_bytes is not set. The process needs up to
	// about four times this at its peak, because listing copies the history and the
	// garbage collector lags behind.
	MaxHistoryBytesDefault = 48 << 20
	// maxAnalysesBytes is the same limit for saved AI analyses.
	maxAnalysesBytes = 32 << 20
)

// The sizes below are what Go uses to hold decoded JSON: the text of an alert
// can be a small part of it. A list of numbers takes 32 bytes for every two or
// three in the file, and each object takes a map.
const (
	wordBytes         = 8
	interfaceBytes    = 16
	numberBytes       = 16
	mapHeaderBytes    = 48
	mapSmallBytes     = 264 // one group of eight entries
	mapEntryBytes     = 80  // an entry of a larger map, spare room included
	incidentBaseBytes = 640
	timeBytes         = 24
	// unknownScale turns the JSON length of a value of another Go type into
	// a safe estimate of its memory.
	unknownScale = 8
)

func stringBytes(s string) int64 { return int64((len(s) + wordBytes - 1) / wordBytes * wordBytes) }

func stringListBytes(list []string) int64 {
	total := int64(cap(list) * interfaceBytes)
	for _, s := range list {
		total += stringBytes(s)
	}
	return total
}

// valueBytes estimates the memory a value uses behind its interface.
func valueBytes(value interface{}) int64 {
	switch typed := value.(type) {
	case nil, bool:
		return 0
	case string:
		return interfaceBytes + stringBytes(typed)
	case float64, int, int64:
		return numberBytes
	case map[string]interface{}:
		return contentBytes(typed)
	case []interface{}:
		total := int64(interfaceBytes + wordBytes + cap(typed)*interfaceBytes)
		for _, item := range typed {
			total += valueBytes(item)
		}
		return total
	case []string:
		return interfaceBytes + wordBytes + stringListBytes(typed)
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return mapSmallBytes
		}
		return mapSmallBytes + int64(len(raw))*unknownScale
	}
}

func contentBytes(content map[string]interface{}) int64 {
	total := int64(mapHeaderBytes)
	switch {
	case len(content) > 8:
		total += int64(len(content)) * mapEntryBytes
	case len(content) > 0:
		total += mapSmallBytes
	}
	for key, value := range content {
		total += stringBytes(key) + valueBytes(value)
	}
	return total
}

// incidentBytes estimates the memory one kept incident uses.
func incidentBytes(rec *IncidentRecord) int64 {
	total := int64(incidentBaseBytes)
	for _, s := range []string{
		rec.ID, rec.OrgID, rec.TeamID, rec.Title, rec.Source, rec.Service, rec.Origin, rec.OnCallError,
		rec.NotifyStatus, rec.NotifyError, rec.DetectionFingerprint, rec.DetectionEpisodeID,
		rec.HighestObservedSeverity, rec.HighestNotifiedSeverity, rec.AssignedTeamID,
	} {
		total += stringBytes(s)
	}
	for _, at := range []*time.Time{rec.AckedAt, rec.ResolvedAt, rec.DetectionFirstSeen, rec.DetectionLastSeen} {
		if at != nil {
			total += timeBytes
		}
	}
	for channel, note := range rec.NotifyNotes {
		total += stringBytes(channel) + stringBytes(note) + mapSmallBytes
	}
	return total + stringListBytes(rec.ChannelsEnabled) + stringListBytes(rec.ChannelsNotified) +
		stringListBytes(rec.AssignedMemberIDs) + contentBytes(rec.Content)
}

// analysisBytes estimates the memory one saved analysis uses. Tool arguments
// and output are kept as raw JSON, so their length is their size.
func analysisBytes(rec *AnalysisRecord) int64 {
	total := int64(incidentBaseBytes) + stringBytes(rec.RawResponse) + stringBytes(rec.Error)
	for i := range rec.ToolCalls {
		call := &rec.ToolCalls[i]
		total += mapSmallBytes + stringBytes(call.Name) + stringBytes(call.Error) + int64(cap(call.Args)+cap(call.Output))
	}
	if rec.Finding != nil {
		total += valueBytes(rec.Finding)
	}
	return total
}

// keepNewest returns how many records at the front (the oldest) must go so the
// rest fit both maxCount and maxBytes. The last record always stays.
func keepNewest[T any](records []*T, maxCount int, maxBytes int64, size func(*T) int64) (drop int, byBytes bool) {
	first := max(0, len(records)-maxCount)
	var total int64
	for i := len(records) - 1; i >= first; i-- {
		total += size(records[i])
		if total > maxBytes && i < len(records)-1 {
			return i + 1, true
		}
	}
	return first, false
}

// trimIncidentsLocked drops the oldest incidents over the count or the byte
// limit. It runs with every write, so an update that makes an incident larger
// counts as well. Sizes are measured again each time: that costs less than the
// write, and a kept total could drift.
func (p *fileProvider) trimIncidentsLocked() {
	kept, byBytes := p.keptIncidentsLocked()
	if len(kept) == len(p.incidents) && len(p.finished) <= len(kept) {
		return
	}
	p.incidents = kept
	stays := make(map[string]time.Time, len(kept))
	for _, rec := range kept {
		if at, ok := p.finished[rec.ID]; ok {
			stays[rec.ID] = at
		}
	}
	p.finished = stays
	if byBytes {
		p.warnHistoryFullLocked()
	}
}

// finishedLocked is when the incident got its last result, or was created when
// that is not known.
func (p *fileProvider) finishedLocked(rec *IncidentRecord) time.Time {
	if at, ok := p.finished[rec.ID]; ok {
		return at
	}
	return rec.CreatedAt
}

// keptIncidentsLocked returns the incidents that fit the limits, in a list of
// its own. Those that wait to be sent or paged always stay, whatever the count
// limit says, and use the memory first. The others that were finished last get
// what is left. The last of all stays whatever its size.
func (p *fileProvider) keptIncidentsLocked() (kept []*IncidentRecord, byBytes bool) {
	type done struct {
		i  int
		at time.Time
	}
	stays := make([]bool, len(p.incidents))
	total := int64(0)
	var others []done
	for i, rec := range p.incidents {
		if stays[i] = p.deliveries.waits(rec.ID); stays[i] {
			total += incidentBytes(rec)
		} else {
			others = append(others, done{i, p.finishedLocked(rec)})
		}
	}
	slices.SortFunc(others, func(a, b done) int { return cmp.Or(b.at.Compare(a.at), b.i-a.i) })
	count := 0
	for _, other := range others[:min(len(others), p.maxIncidents)] {
		size := incidentBytes(p.incidents[other.i])
		if count > 0 && total+size > p.maxHistoryBytes {
			byBytes = true
			break
		}
		stays[other.i] = true
		count, total = count+1, total+size
	}
	kept = make([]*IncidentRecord, 0, count+len(p.deliveries.ofIncident))
	for i, rec := range p.incidents {
		if stays[i] {
			kept = append(kept, rec)
		}
	}
	return kept, byBytes
}

// warnHistoryFullLocked says once per process that size, not count, now
// decides how many incidents are kept.
func (p *fileProvider) warnHistoryFullLocked() {
	if p.historyFullWarned {
		return
	}
	p.historyFullWarned = true
	log.Printf("storage: incident history reached storage.file.max_history_bytes (%d); the oldest incidents are dropped, %d kept. Raise it together with the memory limit, or use Postgres storage to keep more", p.maxHistoryBytes, len(p.incidents))
}

// maxContentDepth is how deeply nested a stored alert may be. Reading JSON
// back fails past a fixed depth, so a deeper alert would keep the store from
// opening again.
const maxContentDepth = 64

const tooDeep = "(nested too deeply to store)"

// limitDepth replaces what lies deeper than depth levels with a note. value
// must be a private copy.
func limitDepth(value interface{}, depth int) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		if depth <= 0 {
			return tooDeep
		}
		for key, item := range typed {
			typed[key] = limitDepth(item, depth-1)
		}
	case []interface{}:
		if depth <= 0 {
			return tooDeep
		}
		for i, item := range typed {
			typed[i] = limitDepth(item, depth-1)
		}
	}
	return value
}

// compactReader drops the whitespace between JSON tokens. Earlier versions
// indented the file, which makes a deeply nested record thousands of times
// larger than its content, and the decoder holds one whole record.
type compactReader struct {
	r                 io.Reader
	inString, escaped bool
}

func (c *compactReader) Read(p []byte) (int, error) {
	for {
		n, err := c.r.Read(p)
		kept := 0
		for _, b := range p[:n] {
			switch {
			case c.escaped:
				c.escaped = false
			case c.inString && b == '\\':
				c.escaped = true
			case b == '"':
				c.inString = !c.inString
			case !c.inString && (b == ' ' || b == '\n' || b == '\t' || b == '\r'):
				continue
			}
			p[kept] = b
			kept++
		}
		if kept > 0 || err != nil || len(p) == 0 {
			return kept, err
		}
	}
}

// recordList reads one list of a history file, record by record.
type recordList func(dec *json.Decoder) error

func listOf[T any](keep func(*T)) recordList {
	return func(dec *json.Decoder) error {
		var rec *T
		if err := dec.Decode(&rec); err != nil {
			return err
		}
		if rec != nil {
			keep(rec)
		}
		return nil
	}
}

// readRecords decodes the records of one history file one by one, so opening a
// large file never holds its text and its records together. lists are the
// record lists by key; other keys are skipped. It returns when the file was
// written.
func readRecords(path string, lists map[string]recordList) (written time.Time, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return written, nil
	}
	if err != nil {
		return written, err
	}
	defer f.Close()
	dec := json.NewDecoder(&compactReader{r: f})
	if err := expectDelim(dec, '{'); err != nil {
		return written, err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return written, err
		}
		name, _ := key.(string)
		if name == "updated_at" {
			if err := dec.Decode(&written); err != nil {
				return written, err
			}
			continue
		}
		read := lists[name]
		if read == nil {
			var skipped json.RawMessage
			if err := dec.Decode(&skipped); err != nil {
				return written, err
			}
			continue
		}
		open, err := dec.Token()
		if err != nil {
			return written, err
		}
		if open == nil {
			continue // a history saved while empty
		}
		if open != json.Delim('[') {
			return written, fmt.Errorf("%q is not a list", name)
		}
		for dec.More() {
			if err := read(dec); err != nil {
				return written, err
			}
		}
		if err := expectDelim(dec, ']'); err != nil {
			return written, err
		}
	}
	if err := expectDelim(dec, '}'); err != nil {
		return written, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return written, errors.New("unexpected data after the end of the file")
	}
	return written, nil
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	got, err := dec.Token()
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("found %v, want %v", got, want)
	}
	return nil
}

// newestKeeper collects records while a file is read and drops the oldest once
// they pass maxBytes, so a file over the limit never fills the memory. The
// file itself is trimmed by the next save.
type newestKeeper[T any] struct {
	maxBytes int64
	size     func(*T) int64
	at       func(*T) time.Time
	// pinned records are never dropped; nil means none is.
	pinned  func(*T) bool
	records []*T
	sizes   []int64
	total   int64
	dropped int
}

func (k *newestKeeper[T]) add(rec *T) {
	size := k.size(rec)
	k.records = append(k.records, rec)
	k.sizes = append(k.sizes, size)
	k.total += size
	for k.total > k.maxBytes && len(k.records) > 1 {
		oldest := -1
		for i, rec := range k.records {
			if k.pinned != nil && k.pinned(rec) {
				continue
			}
			if oldest < 0 || k.at(rec).Before(k.at(k.records[oldest])) {
				oldest = i
			}
		}
		if oldest < 0 {
			return
		}
		k.total -= k.sizes[oldest]
		copy(k.records[oldest:], k.records[oldest+1:])
		k.records[len(k.records)-1] = nil
		k.records = k.records[:len(k.records)-1]
		k.sizes = append(k.sizes[:oldest], k.sizes[oldest+1:]...)
		k.dropped++
	}
}

// savedList is one list of a history file: its key and how each record is
// encoded.
type savedList struct {
	key    string
	count  int
	record func(i int) any
}

func listed[T any](key string, records []*T) savedList {
	return savedList{key, len(records), func(i int) any { return records[i] }}
}

// writeRecords writes one history file, encoding a record at a time, so a save
// needs memory for its largest record and not for the whole history. A list
// without records is left out, except the last one.
func writeRecords(path string, version int, lists ...savedList) error {
	return writeFileAtomicSyncFunc(path, 0o644, func(w io.Writer) error {
		out := bufio.NewWriterSize(w, 64<<10)
		updated, err := json.Marshal(time.Now().UTC())
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(out, "{\"version\":%d,\"updated_at\":%s", version, updated); err != nil {
			return err
		}
		enc := json.NewEncoder(out)
		for at, list := range lists {
			if list.count == 0 && at < len(lists)-1 {
				continue
			}
			if _, err := fmt.Fprintf(out, ",%q:[\n", list.key); err != nil {
				return err
			}
			for i := range list.count {
				if i > 0 {
					if err := out.WriteByte(','); err != nil {
						return err
					}
				}
				if err := enc.Encode(list.record(i)); err != nil {
					return err
				}
			}
			if err := out.WriteByte(']'); err != nil {
				return err
			}
		}
		if _, err := out.WriteString("}\n"); err != nil {
			return err
		}
		return out.Flush()
	})
}
