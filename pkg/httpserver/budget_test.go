package httpserver

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"
	"weak"

	"github.com/gofiber/fiber/v2"
)

func (b *budgets) all() []*budget {
	return []*budget{b.small, b.large, b.objects, b.arrays, b.reads, b.slowReads}
}

// quick makes a budget that is used up answer at once.
func (b *budgets) quick() *budgets {
	for _, budget := range b.all() {
		budget.wait = time.Millisecond
	}
	b.answers.wait = time.Millisecond
	return b
}

func expectAllFree(t *testing.T, b *budgets) {
	t.Helper()
	eventually(t, "every budget is free again", func() bool {
		for _, budget := range b.all() {
			if budget.heldNow() != 0 {
				return false
			}
		}
		return b.answers.heldNow() == 0
	})
}

// Large bodies in progress never use the memory kept for small ones, and a
// body that finds no memory is told to try again before anything handles it.
func TestLargeBodiesLeaveRoomForSmallOnes(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{SignedIn: func(*fiber.Ctx) bool { return true }}, budgets)
	entered, release := make(chan struct{}), make(chan struct{})
	app.Post("/api/agent/runbooks", func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendStatus(200)
	})
	handled := 0
	app.Post("/api/incidents", func(c *fiber.Ctx) error { handled++; return c.SendStatus(200) })

	const holders = largeUploadBudget / uploadBytes
	done := make(chan int, holders)
	full := bytes.Repeat([]byte("a"), uploadBytes)
	for range holders {
		go func() {
			resp, _ := post(t, app, "/api/agent/runbooks", full)
			done <- resp.StatusCode
		}()
	}
	for range holders {
		<-entered
	}
	large := []byte(`{"a":"` + strings.Repeat("x", smallBody) + `"}`)
	small := []byte(`{"title":"` + strings.Repeat("x", smallBody/4) + `"}`)
	for _, gzipped := range []bool{false, true} {
		send := func(body []byte) *http.Response {
			if gzipped {
				resp, _ := post(t, app, "/api/incidents", gzipBytes(t, append(body, bytes.Repeat([]byte(" "), 2*smallBody*(len(body)/smallBody))...)), "Content-Encoding", "gzip")
				return resp
			}
			resp, _ := post(t, app, "/api/incidents", body)
			return resp
		}
		before := handled
		if resp := send(large); resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || handled != before {
			t.Errorf("gzip=%t: a large alert answered %d retry %q handled %t, want 503 and not handled", gzipped, resp.StatusCode, resp.Header.Get("Retry-After"), handled != before)
		}
		if resp := send(small); resp.StatusCode != 200 {
			t.Errorf("gzip=%t: a small alert answered %d, want 200", gzipped, resp.StatusCode)
		}
	}
	for range holders {
		release <- struct{}{}
	}
	for range holders {
		if status := <-done; status != 200 {
			t.Errorf("an upload answered %d", status)
		}
	}
	expectAllFree(t, budgets)
	if resp, _ := post(t, app, "/api/incidents", large); resp.StatusCode != 200 {
		t.Errorf("after the uploads a large alert answered %d, want 200", resp.StatusCode)
	}
}

// The smallest alerts need no share of the memory, so they are accepted even
// when nothing of it is free.
func TestSmallestAlertsNeedNoBudget(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{}, budgets)
	app.Post("/api/incidents", func(c *fiber.Ctx) error { return c.SendStatus(200) })
	for _, budget := range []*budget{budgets.small, budgets.large} {
		if !budget.takeNow(budget.max, budget.max) {
			t.Fatal("the budget is not free")
		}
	}
	alert := []byte(`{"title":"` + strings.Repeat("x", freeBody/2) + `"}`)
	if resp, _ := post(t, app, "/api/incidents", alert); resp.StatusCode != 200 {
		t.Errorf("a plain alert answered %d, want 200", resp.StatusCode)
	}
	if resp, _ := post(t, app, "/api/incidents", gzipBytes(t, alert), "Content-Encoding", "gzip"); resp.StatusCode != 200 {
		t.Errorf("a gzip alert answered %d, want 200", resp.StatusCode)
	}
	if resp, _ := post(t, app, "/api/incidents", bytes.Repeat([]byte("a"), freeBody+1)); resp.StatusCode != 503 {
		t.Errorf("a larger body answered %d, want 503", resp.StatusCode)
	}
}

// Only so many gzip bodies are unpacked at once; the next one waits its turn.
func TestUnpackingIsLimited(t *testing.T) {
	budgets := newBudgets()
	for range maxUnpackers {
		budgets.unpackers <- struct{}{}
	}
	share := &uploadShare{budgets: budgets}
	defer share.release()
	packed := gzipBytes(t, make([]byte, smallBody))
	done := make(chan error, 1)
	go func() {
		_, err := unpack(packed, maxBodyBytes, share)
		done <- err
	}()
	eventually(t, "the body has its memory", func() bool { return budgets.large.heldNow() > 0 })
	select {
	case <-done:
		t.Fatal("unpacked past the limit")
	default:
	}
	<-budgets.unpackers
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if waiting := len(budgets.unpackers); waiting != maxUnpackers-1 {
		t.Errorf("%d places taken, want %d", waiting, maxUnpackers-1)
	}
}

// Every way a request can end gives its memory back.
func TestMemoryIsGivenBack(t *testing.T) {
	budgets := newBudgets()
	app := newApp(Options{}, budgets)
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		if c.Query("panic") != "" {
			panic("handler failed")
		}
		return c.SendStatus(200)
	})
	big := bytes.Repeat([]byte("a"), 200<<10)
	for _, test := range []struct {
		path, encoding string
		body           []byte
		status         int
	}{
		{"/api/incidents", "identity", big, 200},
		{"/api/incidents", "gzip", gzipBytes(t, big), 200},
		{"/api/incidents?panic=1", "gzip", gzipBytes(t, big), 500},
		{"/api/incidents", "gzip", gzipBytes(t, make([]byte, 2<<20)), 413},
		{"/api/incidents", "gzip", gzipBytes(t, big)[:100], 400},
		{"/api/incidents", "identity", []byte(strings.Repeat("[", 100)), 400},
	} {
		if resp, answer := post(t, app, test.path, test.body, "Content-Encoding", test.encoding); resp.StatusCode != test.status {
			t.Errorf("%s %s: %d %.80s, want %d", test.path, test.encoding, resp.StatusCode, answer, test.status)
		}
		expectAllFree(t, budgets)
	}
}

// A handler that decoded its body gives the memory back before its slow work,
// and a streamed answer does not hold it either.
func TestBodyMemoryIsNotHeldWhileSending(t *testing.T) {
	budgets := newBudgets()
	app := newApp(Options{}, budgets)
	var whileSending int64
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		if budgets.large.heldNow() == 0 {
			return c.SendStatus(fiber.StatusTeapot)
		}
		ReleaseBody(c)
		whileSending = budgets.large.heldNow() + int64(len(c.Body()))
		return c.SendStatus(200)
	})
	if resp, _ := post(t, app, "/api/incidents", bytes.Repeat([]byte("a"), 200<<10)); resp.StatusCode != 200 || whileSending != 0 {
		t.Errorf("status %d, %d bytes still held after the release", resp.StatusCode, whileSending)
	}
	expectAllFree(t, budgets)
}

// Uploads that stop arriving hold memory only until another request needs it.
func TestStalledUploadGivesWay(t *testing.T) {
	budgets := newBudgets()
	budgets.large = newBudget(uploadBytes)
	budgets.large.grace = 0
	app := echoApp(Options{}, budgets)
	address := serve(t, app, 100, 10)
	const each = 1 << 20
	var stalled []*client
	for range uploadBytes / each {
		c := dial(t, address)
		c.send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", each, strings.Repeat("a", each-1))
		stalled = append(stalled, c)
	}
	eventually(t, "the stalled uploads hold the whole budget", func() bool { return budgets.large.heldNow() == uploadBytes })
	c := dial(t, address)
	body := strings.Repeat("b", 200<<10)
	c.send("POST /api/incidents HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if status, _, answer := c.answer(); status != 200 || answer != body {
		t.Fatalf("a complete request answered %d, want 200", status)
	}
	// Uploads that were not needed can still finish.
	last := stalled[len(stalled)-1]
	last.send("a")
	if status, _, _ := last.answer(); status != 200 {
		t.Errorf("the newest upload answered %d, want 200", status)
	}
}

// Decoded alerts are admitted by what they cost. Costly ones and arrays leave
// room for ordinary alerts.
func TestDecodedAlertsAreLimited(t *testing.T) {
	object := jsonShape{values: 50_000}
	array := jsonShape{values: 50_000, array: true, items: 500}
	ordinary := jsonShape{values: 200}
	budgets := newBudgets().quick()
	var held []func()
	fill := func(shape jsonShape) int {
		for count := 0; ; count++ {
			release, ok := budgets.admitDecoded(100_000, shape)
			if !ok {
				return count
			}
			held = append(held, release)
		}
	}
	if count := fill(object); count == 0 || int64(count)*decodedCost(100_000, 50_000) > objectBudget/2 {
		t.Errorf("%d costly alerts were admitted", count)
	}
	for _, release := range held {
		release()
	}
	held = nil
	// Many small requests can cost as much together as a few large ones.
	costly := jsonShape{values: 5_000}
	if count := fill(costly); count == 0 || int64(count)*decodedCost(100_000, 5_000) > objectBudget/2 {
		t.Errorf("%d alerts of 5,000 values were admitted", count)
	}
	if count := fill(array); count == 0 || int64(count)*decodedCost(100_000, 50_000) > arrayBudget/2 {
		t.Errorf("%d costly arrays were admitted", count)
	}
	release, ok := budgets.admitDecoded(20_000, ordinary)
	if !ok {
		t.Fatal("an ordinary alert is refused")
	}
	release()
	for _, release := range held {
		release()
	}
	expectAllFree(t, budgets)
	// The largest alert the settings allow is admitted when nothing else runs.
	release, ok = budgets.admitDecoded(maxBodyBytes, jsonShape{values: maxAlertValues, array: true})
	if !ok {
		t.Fatal("the largest alert is never admitted")
	}
	release()
}

// However costly each one is, alerts that need more than an ordinary one can't
// use up the memory all of them share.
func TestOrdinaryAlertsAlwaysHaveRoom(t *testing.T) {
	budgets := newBudgets().quick()
	cost := func(values int) int64 { return decodedCost(20_000, values) }
	for _, array := range []bool{false, true} {
		for _, values := range []int{50_000, 9_900, 3_000, 2_000, 500} {
			if cost(values) <= cheapAlert {
				t.Fatalf("%d values cost %d, which is an ordinary alert", values, cost(values))
			}
			for admitted := true; admitted; {
				_, admitted = budgets.admitDecoded(20_000, jsonShape{values: values, array: array})
			}
		}
		for range 100 {
			if _, ok := budgets.admitDecoded(4_000, jsonShape{values: 60, array: array}); !ok {
				t.Fatalf("array=%t: an ordinary alert is refused", array)
			}
		}
	}
}

// A handler that has stored the alerts gives their memory back before it goes
// on, once.
func TestReleaseAlertGivesTheMemoryBack(t *testing.T) {
	budgets := newBudgets()
	app := newApp(Options{}, budgets)
	app.Post("/api/incidents", func(c *fiber.Ctx) error {
		before := budgets.objects.heldNow()
		ReleaseAlert(c)
		ReleaseAlert(c)
		return c.SendString(fmt.Sprint(before > 0, budgets.objects.heldNow()))
	})
	app.Post("/api/other", func(c *fiber.Ctx) error { ReleaseAlert(c); return c.SendStatus(200) })
	if _, answer := post(t, app, "/api/incidents", []byte(`{"a":1}`)); answer != "true 0" {
		t.Errorf("got %q, want memory held before the release and none after", answer)
	}
	if resp, _ := post(t, app, "/api/other", []byte(`{}`)); resp.StatusCode != 200 {
		t.Errorf("a route without an alert answered %d", resp.StatusCode)
	}
	expectAllFree(t, budgets)
}

// A body that outgrows the budget for small ones is counted all the time it
// waits for room in the other, because its buffer is still there.
func TestGrowingBodyIsCountedWhileItWaits(t *testing.T) {
	budgets := newBudgets()
	budgets.large.wait = hangGuard
	if !budgets.large.takeNow(largeUploadBudget, largeUploadBudget) {
		t.Fatal("the budget is not free")
	}
	share := &uploadShare{budgets: budgets}
	if !share.growTo(smallBody, false) || budgets.small.heldNow() != smallBody {
		t.Fatalf("%d bytes held, want %d", budgets.small.heldNow(), smallBody)
	}
	if share.growTo(2*smallBody, false) || budgets.small.heldNow() != smallBody {
		t.Fatalf("a refused body holds %d bytes, want %d", budgets.small.heldNow(), smallBody)
	}
	grown := make(chan bool, 1)
	go func() { grown <- share.growTo(2*smallBody, true) }()
	budgets.large.give(smallBody)
	// It needs twice of that, so it still waits.
	for range 100 {
		if held := budgets.small.heldNow(); held != smallBody {
			t.Fatalf("%d bytes counted while waiting, want %d", held, smallBody)
		}
		runtime.Gosched()
	}
	budgets.large.give(largeUploadBudget - smallBody)
	if !<-grown {
		t.Fatal("refused with the budget free")
	}
	if small, large := budgets.small.heldNow(), budgets.large.heldNow(); small != 0 || large != 2*smallBody {
		t.Errorf("small %d and large %d held, want 0 and %d", small, large, 2*smallBody)
	}
	share.release()
	expectAllFree(t, budgets)
}

// An upload closed to free memory is not handled, even when its last byte came
// at the same moment: the client sends it again.
func TestUploadClosedForMemoryIsNotHandled(t *testing.T) {
	budgets := newBudgets()
	budgets.small = newBudget(smallBody)
	budgets.small.grace = 0
	client, server := net.Pipe()
	defer client.Close()
	share := &uploadShare{budgets: budgets, conn: server}
	if !share.growTo(smallBody, false) {
		t.Fatal("the budget is not free")
	}
	share.arriving()
	other := make(chan bool, 1)
	go func() { other <- budgets.small.take(1, smallBody, nil) }()
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("the upload was not closed: %v", err)
	}
	app := fiber.New()
	app.Post("/", func(c *fiber.Ctx) error {
		if _, err := readBody(c, smallBody, share); err != errConnection {
			t.Errorf("readBody gave %v, want %v", err, errConnection)
		}
		return nil
	})
	post(t, app, "/", []byte("{}"))
	share.release()
	if !<-other {
		t.Error("the memory was not handed on")
	}
}

// A gzip reader kept for the next body must not keep the last one.
func TestPooledGzipReaderForgetsTheBody(t *testing.T) {
	reader := new(gzip.Reader)
	input := func() weak.Pointer[[1 << 20]byte] {
		var body [1 << 20]byte
		large := &body
		copy(large[:], gzipBytes(t, []byte("alert")))
		if err := reader.Reset(bytes.NewReader(large[:])); err != nil {
			t.Fatal(err)
		}
		_, _ = reader.Read(make([]byte, 5))
		return weak.Make(large)
	}()
	forgetInput(reader)
	eventually(t, "the body is collected", func() bool { runtime.GC(); return input.Value() == nil })
	runtime.KeepAlive(reader)
}

// An alert past the decoded budget is refused before a handler sees it.
func TestAlertPastTheDecodedBudgetIsRefused(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{}, budgets)
	handled := 0
	app.Post("/api/incidents", func(c *fiber.Ctx) error { handled++; return c.SendStatus(200) })
	if !budgets.objects.take(objectBudget, objectBudget, nil) {
		t.Fatal("the budget is not free")
	}
	resp, _ := post(t, app, "/api/incidents", []byte(`{"a":1}`))
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || handled != 0 {
		t.Errorf("status %d, handled %d times, want 503 and none", resp.StatusCode, handled)
	}
	budgets.objects.give(objectBudget)
	if resp, _ := post(t, app, "/api/incidents", []byte(`{"a":1}`)); resp.StatusCode != 200 || handled != 1 {
		t.Errorf("sent again it answered %d and was handled %d times, want 200 and once", resp.StatusCode, handled)
	}

}
