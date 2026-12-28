package common

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"

	"golang.org/x/sync/semaphore"
)

func contentOfBytes(n int) map[string]interface{} {
	return map[string]interface{}{"title": "Checkout is down", "Logs": strings.Repeat("x", n)}
}

// Large alerts are rendered two megabytes at a time over all channels, in the
// order they came. A larger one gets a turn too, and a small one never waits.
func TestLargeAlertsAreRenderedInTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
		var mu sync.Mutex
		held, most := 0, 0
		var order []int
		render := func(id, size int, takes time.Duration) {
			s := &sendScope{limit: time.Hour}
			err := s.inTurn(contentOfBytes(size), func() error {
				mu.Lock()
				order, held = append(order, id), held+size
				most = max(most, held)
				mu.Unlock()
				time.Sleep(takes) // testlint:allow the clock of the test's bubble
				mu.Lock()
				defer mu.Unlock()
				held -= size
				return nil
			})
			if err != nil {
				t.Errorf("%d: %v", id, err)
			}
		}
		sizes := []int{1 << 20, 900 << 10, 5 << 20, 100 << 10, 1 << 20, 1 << 20}
		for id, size := range sizes {
			go render(id, size, time.Second)
			synctest.Wait()
		}
		taken := func() []int {
			mu.Lock()
			defer mu.Unlock()
			got := order
			order = nil
			return got
		}
		if order := taken(); len(order) != 2 {
			t.Errorf("%v are rendered at once", order)
		}
		render(9, minTurnBytes-1000, 0) // it does not wait, though all is taken
		if order := taken(); len(order) != 1 {
			t.Errorf("a small alert waited: %v", order)
		}
		time.Sleep(time.Minute) // testlint:allow the clock of the test's bubble
		// 3 and 4 fit together, and 5 only after one of them.
		if got := taken(); len(got) != 4 || got[0] != 2 || got[1]+got[2] != 7 || got[3] != 5 {
			t.Errorf("the turns came as %v", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if most > 5<<20 {
			t.Errorf("%d bytes were rendered at once", most)
		}
	})
	renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
}

// Whatever ends a render, its room is free again, and so is that of an alert
// that did not wait to the end.
func TestATurnIsGivenBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
		large := contentOfBytes(maxRenderedAtOnce)
		s := &sendScope{limit: 10 * time.Second}
		if err := withoutPanic(func() error { return s.inTurn(large, func() error { panic("no") }) }); err == nil {
			t.Error("the panic is lost")
		}
		failed := errors.New("no")
		if err := s.inTurn(large, func() error { return failed }); err != failed {
			t.Error(err)
		}
		// While one is rendered, others wait as long as a send may take, or until
		// Versus stops.
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = s.inTurn(large, func() error {
				time.Sleep(time.Minute) // testlint:allow the clock of the test's bubble
				return nil
			})
		}()
		synctest.Wait()
		start := time.Now()
		if err := s.inTurn(large, func() error { return nil }); err != errNoTurn || time.Since(start) != s.limit {
			t.Errorf("%v after %s", err, time.Since(start))
		}
		stopping, stop := context.WithCancel(context.Background())
		stop()
		stopped := &sendScope{limit: time.Hour, parent: stopping}
		if err := stopped.inTurn(large, func() error { return nil }); err != errNoTurn {
			t.Error(err)
		}
		<-done
		if err := s.inTurn(large, func() error { return nil }); err != nil {
			t.Errorf("the room is not free: %v", err)
		}
	})
	renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
}

// An alert that waited is whole, however long it took. One that got no turn in
// time arrives as a short version that says why.
func TestAnAlertThatWaitsForItsTurnStillArrives(t *testing.T) {
	inRepository(t)
	for _, channel := range alertChannels {
		for name, busy := range map[string]time.Duration{"waited": 9 * time.Second, "no turn": time.Hour} {
			synctest.Test(t, func(t *testing.T) {
				renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
				forgetWarnings()
				if !renderTurns.TryAcquire(maxRenderedAtOnce) {
					t.Fatal("there is no room")
				}
				defer time.AfterFunc(busy, func() { renderTurns.Release(maxRenderedAtOnce) }).Stop()
				sender, service := channelWith(channel, userTemplate(t, "{{ .title }}: {{ .wait.Pass }}the end {{ .AckURL }}"))
				content := contentOfBytes(100 << 10)
				content["AckURL"], content["wait"] = limitAckURL, &slowValue{}
				var note string
				var err error
				lines := logged(t, func() { note, err = sender.SendAlertWithNote(plainIncident(content)) })
				if err != nil || len(service.bodies) != 1 {
					t.Fatalf("%s, %s: %d requests, %v", channel, name, len(service.bodies), err)
				}
				text := shown(channel, service.bodies[0])
				want, wantNote, wantLines := []string{"Checkout is down: the end"}, "", 0
				if name == "no turn" {
					want, wantNote, wantLines = []string{"Checkout is down", noTurnText, limitAckURL}, NoteNoTurn, 1
				}
				for _, part := range want {
					if !strings.Contains(text, part) {
						t.Errorf("%s, %s: %q is missing in %.1500s", channel, name, part, text)
					}
				}
				if note != wantNote || strings.Count(lines, "\n") != wantLines || wantLines > 0 && !strings.Contains(lines, "large alerts") {
					t.Errorf("%s, %s: note %q, log %s", channel, name, note, lines)
				}
			})
		}
	}
	renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
	forgetWarnings()
}

// Waiting for a turn, rendering and sending each have their own time. An alert
// that uses most of all three arrives, is recorded as sent and keeps its note.
func TestAnAlertThatUsesAllItsTimeIsRecordedAsSent(t *testing.T) {
	const slowest = 9900 * time.Millisecond
	answered := `{"ok":true,"code":0,"status":0,"channel":"c","ts":"1"}`
	for _, channel := range alertChannels {
		synctest.Test(t, func(t *testing.T) {
			renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
			forgetWarnings()
			if !renderTurns.TryAcquire(maxRenderedAtOnce) {
				t.Fatal("there is no room")
			}
			defer time.AfterFunc(slowest, func() { renderTurns.Release(maxRenderedAtOnce) }).Stop()
			sender, service := channelWith(channel, userTemplate(t, "{{ .title }} {{ range .n }}{{ $.wait.Pass }}{{ end }}"), answer{status: 200, body: answered, takes: slowest})
			content := contentOfBytes(100 << 10)
			content["n"], content["wait"] = 3, &slowValue{takes: 5010 * time.Millisecond}
			provider, start := sender.(core.AlertProvider), time.Now()
			var result core.AlertResult
			logged(t, func() { result = core.NewAlert(provider).SendAllAlerts(plainIncident(content)) })
			want := NoteStartOnly
			if channel == "email" {
				want = NoteTooSlow
			}
			took := time.Since(start)
			time.Sleep(time.Minute) // testlint:allow the clock of the test's bubble
			if result.Err != nil || len(service.bodies) != 1 || result.Notes[provider.Name()] != want || took < 29*time.Second || took > core.LongestSend(config.DefaultSendTimeout) {
				t.Errorf("%s: %d requests after %s, %+v", channel, len(service.bodies), took, result)
			}
		})
	}
	renderTurns = semaphore.NewWeighted(maxRenderedAtOnce)
	forgetWarnings()
}

// An alert that got no CPU time until all its time was over is not sent any
// more, so one that is recorded as failed did not arrive.
func TestAnAlertRecordedAsFailedDidNotArrive(t *testing.T) {
	for _, channel := range alertChannels {
		for name, takes := range map[string]time.Duration{"before the end": 29 * time.Second, "after the end": 32 * time.Second} {
			synctest.Test(t, func(t *testing.T) {
				forgetWarnings()
				sender, service := channelWith(channel, userTemplate(t, "{{ .title }} {{ .wait.Pass }}"), answer{status: 200, body: "{}", takes: 5 * time.Second})
				var result core.AlertResult
				logged(t, func() {
					result = core.NewAlert(sender.(core.AlertProvider)).SendAllAlerts(plainIncident(map[string]interface{}{"title": "Down", "wait": &slowValue{takes: takes}}))
				})
				time.Sleep(time.Minute) // testlint:allow the clock of the test's bubble
				if result.Err == nil || service.answered != 0 {
					t.Errorf("%s, %s: %d messages arrived, %+v", channel, name, service.answered, result)
				}
			})
		}
	}
	forgetWarnings()
}

// All renders of one mail share the time of one.
func TestTheRendersOfAMailShareTheirTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		forgetWarnings()
		wait := &slowValue{}
		sender, service := channelWith("email", userTemplate(t, "{{ .wait.Pass }}"+strings.Repeat("<p>{{ .Logs }}</p>", 8)))
		start := time.Now()
		var note string
		logged(t, func() {
			note, _ = sender.SendAlertWithNote(plainIncident(map[string]interface{}{"title": "Down", "Logs": strings.Repeat("x", 1<<20), "wait": wait}))
		})
		if took := time.Since(start); took > 13*time.Second || wait.passes != 2 || note != "" || len(service.bodies) != 1 {
			t.Errorf("%d renders took %s, note %q, %d mails", wait.passes, took, note, len(service.bodies))
		}
	})
	forgetWarnings()
}

func TestTheSizeOfAContentCountsAllItsTexts(t *testing.T) {
	text := strings.Repeat("x", 100)
	for name, content := range map[string]map[string]interface{}{
		"text": {"a": text}, "list": {"a": []interface{}{text}}, "lines": {"a": []string{text}}, "object": {"a": map[string]interface{}{"b": text}},
		"objects": {"a": []map[string]interface{}{{"b": text}}}, "name": {text: nil},
	} {
		if size := contentBytes(content); size < 100 || size > 800 {
			t.Errorf("%s: %d", name, size)
		}
	}
	if size := contentBytes(map[string]interface{}{"a": make([]interface{}, 1000)}); size < 16000 {
		t.Errorf("many values: %d", size)
	}
	entries := make([]interface{}, 1000)
	for i := range entries {
		entries[i] = map[string]interface{}{}
	}
	if size := contentBytes(map[string]interface{}{"alerts": entries}); size < minTurnBytes {
		t.Errorf("many objects: %d", size)
	}
}
