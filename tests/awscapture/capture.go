// Package awscapture serves one account's read-only AWS capture to the
// collector in tests: the account's CloudTrail write events through
// LookupEvents, replayed in time order, and its EC2 network inventory through
// the EC2 reads, with EC2's answers to filters, unknown IDs, malformed IDs
// and pages. The capture is data a person collected from a real account
// (AWS CLI JSON); it lives only in the gitignored testdata folder, and a test
// that needs it skips when it is missing.
//
// Layout of a capture folder (one account):
//
//	cloudtrail/<region>/hNN.json   LookupEvents answers, every page merged: {"Events": [...]}
//	inventory/<region>/ec2-describe-<what>.json
//	inventory/<region>/prefix-list-entries/<pl-id>.json
//	inventory/<region>/eks-list-clusters.json, eks/describe-<cluster>.json
package awscapture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event is one captured CloudTrail event, as LookupEvents returns it.
type Event struct {
	ID, Name, Source string
	// Time is the event's own time (the inner eventTime).
	Time      time.Time
	Resources []Resource
	// Raw is the CloudTrailEvent document.
	Raw string
	// Failed holds the event's error code, if any.
	Failed string
}

// Resource is one entry of a LookupEvents event's Resources list.
type Resource struct {
	ResourceType string `json:"ResourceType,omitempty"`
	ResourceName string `json:"ResourceName,omitempty"`
}

// Capture is one account's capture, with the account ID it was read from
// replaced by Account everywhere.
type Capture struct {
	Dir string
	// Account is the account ID the capture is served as.
	Account string
	// Regions are the Regions with inventory or events, sorted.
	Regions []string
	// Start is the oldest event time.
	Start time.Time

	events map[string][]Event // by Region, oldest first

	mu        sync.Mutex
	inventory map[string]map[string][]byte // Region -> file -> JSON
	calls     map[string]int               // "<region>/<Action>[/filtered]"
	reads     []InterfaceRead
}

// InterfaceRead is one read of named network interfaces or of the
// interfaces of named instances.
type InterfaceRead struct {
	Region string
	Filter string
	IDs    []string
	Error  string
}

// Load reads the capture in dir, serving it as account: every occurrence of
// the account ID the events were recorded in is replaced by account.
func Load(dir, account string) (*Capture, error) {
	capture := &Capture{Dir: dir, Account: account, events: map[string][]Event{}, inventory: map[string]map[string][]byte{}, calls: map[string]int{}}
	regions := map[string]bool{}
	trails, _ := filepath.Glob(filepath.Join(dir, "cloudtrail", "*", "h*.json"))
	sort.Strings(trails)
	type page struct {
		Events []struct {
			EventID         string     `json:"EventId"`
			EventName       string     `json:"EventName"`
			EventSource     string     `json:"EventSource"`
			Resources       []Resource `json:"Resources"`
			CloudTrailEvent string     `json:"CloudTrailEvent"`
		} `json:"Events"`
	}
	var real string
	seen := map[string]bool{}
	for _, file := range trails {
		region := filepath.Base(filepath.Dir(file))
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		var got page
		if err := json.Unmarshal(data, &got); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for _, item := range got.Events {
			if seen[item.EventID] {
				continue
			}
			seen[item.EventID] = true
			var inner struct {
				EventTime string `json:"eventTime"`
				Recipient string `json:"recipientAccountId"`
				ErrorCode string `json:"errorCode"`
			}
			if err := json.Unmarshal([]byte(item.CloudTrailEvent), &inner); err != nil {
				return nil, fmt.Errorf("%s: event %s: %w", file, item.EventID, err)
			}
			at, err := time.Parse(time.RFC3339, inner.EventTime)
			if err != nil {
				return nil, fmt.Errorf("%s: event %s time: %w", file, item.EventID, err)
			}
			if real == "" && len(inner.Recipient) == 12 {
				real = inner.Recipient
			}
			capture.events[region] = append(capture.events[region], Event{ID: item.EventID, Name: item.EventName, Source: item.EventSource,
				Time: at.UTC(), Resources: item.Resources, Raw: item.CloudTrailEvent, Failed: inner.ErrorCode})
			regions[region] = true
		}
	}
	if real == "" {
		return nil, fmt.Errorf("%s holds no CloudTrail event naming its account", dir)
	}
	for region, list := range capture.events {
		for index := range list {
			list[index].Raw = strings.ReplaceAll(list[index].Raw, real, account)
			for r := range list[index].Resources {
				list[index].Resources[r].ResourceName = strings.ReplaceAll(list[index].Resources[r].ResourceName, real, account)
			}
		}
		sort.SliceStable(list, func(a, b int) bool { return list[a].Time.Before(list[b].Time) })
		if len(list) > 0 && (capture.Start.IsZero() || list[0].Time.Before(capture.Start)) {
			capture.Start = list[0].Time
		}
		capture.events[region] = list
	}
	files, _ := filepath.Glob(filepath.Join(dir, "inventory", "*", "*.json"))
	entries, _ := filepath.Glob(filepath.Join(dir, "inventory", "*", "prefix-list-entries", "*.json"))
	clusters, _ := filepath.Glob(filepath.Join(dir, "inventory", "*", "eks", "*.json"))
	for _, file := range append(append(files, entries...), clusters...) {
		rel, _ := filepath.Rel(filepath.Join(dir, "inventory"), file)
		region, name, _ := strings.Cut(rel, string(filepath.Separator))
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if capture.inventory[region] == nil {
			capture.inventory[region] = map[string][]byte{}
		}
		capture.inventory[region][filepath.ToSlash(name)] = bytes.ReplaceAll(data, []byte(real), []byte(account))
		regions[region] = true
	}
	for region := range regions {
		capture.Regions = append(capture.Regions, region)
	}
	sort.Strings(capture.Regions)
	return capture, nil
}

// Events are the captured events of a Region, oldest first.
func (capture *Capture) Events(region string) []Event { return capture.events[region] }

// Calls takes the counts of the calls served since the last take, by
// "<region>/<Action>" (a filtered or by-ID read adds "/filtered" or "/ids").
func (capture *Capture) Calls() map[string]int {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	out := capture.calls
	capture.calls = map[string]int{}
	return out
}

// InterfaceReads takes the named interface reads served since the last take.
func (capture *Capture) InterfaceReads() []InterfaceRead {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	out := capture.reads
	capture.reads = nil
	return out
}

func (capture *Capture) count(key string) {
	capture.mu.Lock()
	capture.calls[key]++
	capture.mu.Unlock()
}

// Replay is the captured feed played back: the captured day, then the same
// day again (Days times in all), each copy Lag after its events happened.
type Replay struct {
	Capture *Capture
	// Offset moves every event: a copy's event is at Time+Offset+copy*24h.
	Offset time.Duration
	// Days is how many times the captured day is played back, one after
	// the other.
	Days int
	// Lag is how long after an event CloudTrail shows it.
	Lag time.Duration
	// Now is the test's clock.
	Now func() time.Time
}

// replayed is one copy of a captured event.
type replayed struct {
	event *Event
	copy  int
	at    time.Time
}

func (replay Replay) visible(region string, start, end time.Time, hasStart, hasEnd bool) []replayed {
	now := replay.Now()
	var out []replayed
	days := max(replay.Days, 1)
	list := replay.Capture.events[region]
	for copy := range days {
		shift := replay.Offset + time.Duration(copy)*24*time.Hour
		for index := range list {
			at := list[index].Time.Add(shift)
			if at.Add(replay.Lag).After(now) {
				break
			}
			if hasStart && at.Before(start) || hasEnd && !at.Before(end) {
				continue
			}
			out = append(out, replayed{event: &list[index], copy: copy, at: at})
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].at.After(out[b].at) })
	return out
}

// copyID is the event ID of one copy: the captured ID for the first.
func copyID(id string, copy int) string {
	if copy == 0 {
		return id
	}
	return id + "-day" + strconv.Itoa(copy+1)
}

// LookupEvents answers one LookupEvents request of a Region from the replay,
// newest first, in pages of MaxResults (50 when unset).
func (replay Replay) LookupEvents(request *http.Request, body []byte, region string) *http.Response {
	var fields map[string]any
	_ = json.Unmarshal(body, &fields)
	timeOf := func(key string) (time.Time, bool) {
		value, ok := fields[key].(float64)
		if !ok {
			return time.Time{}, false
		}
		return time.Unix(0, int64(value*1e9)).UTC(), true
	}
	start, hasStart := timeOf("StartTime")
	end, hasEnd := timeOf("EndTime")
	size := 50
	if value, ok := fields["MaxResults"].(float64); ok && value > 0 {
		size = int(value)
	}
	offset := 0
	if token, ok := fields["NextToken"].(string); ok {
		offset, _ = strconv.Atoi(token)
	}
	replay.Capture.count(region + "/LookupEvents")
	matching := replay.visible(region, start, end, hasStart, hasEnd)
	page := []any{}
	for index := offset; index < len(matching) && index < offset+size; index++ {
		item := matching[index]
		raw := item.event.Raw
		id := copyID(item.event.ID, item.copy)
		var document map[string]any
		if err := json.Unmarshal([]byte(raw), &document); err == nil {
			document["eventTime"] = item.at.Format(time.RFC3339)
			document["eventID"] = id
			if encoded, err := json.Marshal(document); err == nil {
				raw = string(encoded)
			}
		}
		page = append(page, map[string]any{"EventId": id, "EventName": item.event.Name, "EventSource": item.event.Source,
			"EventTime": item.at.Unix(), "ReadOnly": "false", "Resources": item.event.Resources, "CloudTrailEvent": raw})
	}
	answer := map[string]any{"Events": page}
	if offset+size < len(matching) {
		answer["NextToken"] = strconv.Itoa(offset + size)
	}
	encoded, _ := json.Marshal(answer)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"application/x-amz-json-1.1"}}, Body: io.NopCloser(bytes.NewReader(encoded)),
		ContentLength: int64(len(encoded)), Request: request}
}
