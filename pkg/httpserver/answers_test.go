package httpserver

import (
	"bufio"
	"net"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
)

func (a *answers) heldNow() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held
}

const largeAnswer = 1 << 20

// answering serves large and small answers, and a stream.
func answering(t *testing.T, budgets *budgets) (address string, time *clock) {
	t.Helper()
	app := newApp(Options{}, budgets)
	large := func(c *fiber.Ctx) error {
		c.Set(fiber.HeaderETag, "x")
		return c.JSON(strings.Repeat("x", largeAnswer-2))
	}
	app.Get("/large", large)
	app.Put("/api/large", large)
	app.Post("/api/incidents", func(c *fiber.Ctx) error { return c.Status(201).JSON(fiber.Map{"status": "Incident created"}) })
	app.Get("/page", func(c *fiber.Ctx) error { return c.SendString(strings.Repeat("x", freeAnswer/2)) })
	app.Get("/stream", func(c *fiber.Ctx) error {
		c.Context().SetBodyStreamWriter(func(w *bufio.Writer) { _, _ = w.WriteString(strings.Repeat("x", largeAnswer)) })
		return nil
	})
	time = new(clock)
	return serveAt(t, app, 200, 10, time.now), time
}

// unread asks for an answer and reads nothing of it.
func unread(t *testing.T, address string) *client {
	t.Helper()
	c := dial(t, address)
	_ = c.Conn.(*net.TCPConn).SetReadBuffer(4 << 10)
	return c.send("GET /large HTTP/1.1\r\n%s\r\n", host)
}

// fillAnswers leaves no room for another large answer.
func fillAnswers(t *testing.T, address string, budgets *budgets) []*client {
	t.Helper()
	var clients []*client
	for held := int64(largeAnswer); held <= answerBudget; held += largeAnswer {
		clients = append(clients, unread(t, address))
		eventually(t, "the answer is counted", func() bool { return budgets.answers.heldNow() >= held })
	}
	eventually(t, "every answer is on its way", func() bool {
		budgets.answers.mu.Lock()
		defer budgets.answers.mu.Unlock()
		for conn := range budgets.answers.conns {
			if conn.writing.Load() == 0 {
				return false
			}
		}
		return true
	})
	return clients
}

// Clients that read nothing hold only so much memory. Whoever needs none of it
// is served as before.
func TestUnreadAnswersAreLimited(t *testing.T) {
	budgets := newBudgets().quick()
	address, _ := answering(t, budgets)
	waiting := fillAnswers(t, address, budgets)
	for range 5 {
		c := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host)
		status, header, answer := c.answer()
		if status != 503 || header.Get("Retry-After") == "" || header.Get("ETag") != "" || header.Get("Content-Type") != fiber.MIMEApplicationJSON || answer != busyAnswer {
			t.Fatalf("%d %v %.100s, want 503 that says when to try again", status, header, answer)
		}
		// The connection is still good.
		if status, _, _ := c.send("GET /page HTTP/1.1\r\n%s\r\n", host).answer(); status != 200 {
			t.Errorf("a small page answers %d", status)
		}
	}
	if held := budgets.answers.heldNow(); held > answerBudget {
		t.Errorf("%d bytes are held, want at most %d", held, answerBudget)
	}
	if status, _, _ := dial(t, address).send("POST /api/incidents HTTP/1.1\r\n%sContent-Length: 7\r\n\r\n{\"a\":1}", host).answer(); status != 201 {
		t.Errorf("an alert answers %d, want 201", status)
	}
	if status, _, body := dial(t, address).send("GET /stream HTTP/1.1\r\n%s\r\n", host).answer(); status != 200 || len(body) != largeAnswer {
		t.Errorf("a stream answers %d with %d bytes", status, len(body))
	}
	// It has done its work, so the client must not be told to send it again.
	if status, _, body := dial(t, address).send("PUT /api/large HTTP/1.1\r\n%sContent-Length: 2\r\n\r\n{}", host).answer(); status != 200 || len(body) != largeAnswer {
		t.Errorf("a change answers %d with %d bytes, want 200 and all of it", status, len(body))
	}

	// One that is read, and one that is given up, make room.
	if status, _, body := waiting[0].answer(); status != 200 || len(body) != largeAnswer {
		t.Errorf("a late reader got %d with %d bytes", status, len(body))
	}
	eventually(t, "a read answer is not counted", func() bool { return budgets.answers.heldNow() <= answerBudget-largeAnswer })
	if status, _, _ := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host).answer(); status != 200 {
		t.Errorf("with room again it answers %d, want 200", status)
	}
	for _, c := range waiting {
		_ = c.Conn.(*net.TCPConn).SetLinger(0)
		c.Close()
	}
	expectAllFree(t, budgets)
}

// Clients that take nothing lose their answers to others.
func TestStalledAnswersGiveWay(t *testing.T) {
	budgets := newBudgets()
	address, time := answering(t, budgets)
	stalled := fillAnswers(t, address, budgets)
	eventually(t, "a new answer finds room", func() bool {
		time.advance(answerGrace)
		status, _, _ := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host).answer()
		return status == 200
	})
	for _, c := range stalled {
		c.Close()
	}
	expectAllFree(t, budgets)
}

// The answer that waits longest is dropped first, and only when more than half
// of the memory is in use.
func TestAnswerThatWaitsLongestIsDroppedFirst(t *testing.T) {
	var time clock
	listener := limitConnections(nil, 100, 1)
	listener.now = time.now
	answers := newAnswers(8)
	add := func(cost int) (*limitedConn, bool) {
		conn := listener.admit(&deadlineConn{})
		held := answers.hold(conn, cost, false)
		conn.writing.Store(time.now().UnixNano())
		time.advance(1)
		return conn, held
	}
	var conns []*limitedConn
	for range 4 {
		conn, _ := add(1)
		conns = append(conns, conn)
	}
	dropped := func() (count int) {
		for i, conn := range conns {
			if conn.isEvicted() {
				if count++; i >= count {
					t.Errorf("answer %d was dropped before an older one", i)
				}
			}
		}
		return count
	}
	time.advance(answerGrace)
	if _, held := add(0); !held || dropped() != 0 {
		t.Fatalf("held %t with %d dropped, want none while half is free", held, dropped())
	}
	if _, held := add(2); !held || dropped() != 2 {
		t.Fatalf("held %t with %d dropped, want the two oldest", held, dropped())
	}
	// Those are on their way out, so nothing more has to go for the same place.
	if _, held := add(0); !held || dropped() != 2 {
		t.Fatalf("held %t with %d dropped, want no other", held, dropped())
	}
	if _, held := add(3); held {
		t.Error("their memory was used again before they were closed")
	}
	for _, conn := range conns {
		conn.releaseAnswer()
		conn.releaseAnswer()
	}
	if held := answers.heldNow(); held != 2 {
		t.Errorf("%d held after the first four are gone, want 2", held)
	}
}

// An answer larger than the whole budget is sent while no other is held.
func TestLargestAnswerIsSentAlone(t *testing.T) {
	budgets := newBudgets()
	budgets.answers = newAnswers(largeAnswer / 2)
	budgets.quick()
	address, _ := answering(t, budgets)
	first := unread(t, address)
	eventually(t, "it is counted", func() bool { return budgets.answers.heldNow() == largeAnswer/2 })
	if status, _, _ := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host).answer(); status != 503 {
		t.Errorf("a second one answers %d, want 503", status)
	}
	if status, _, body := first.answer(); status != 200 || len(body) != largeAnswer {
		t.Errorf("%d with %d bytes, want all of it", status, len(body))
	}
	expectAllFree(t, budgets)
}

// Only so many handlers load large records at once, and they leave room for
// ordinary alerts.
func TestLargeReadsAreLimited(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{}, budgets)
	entered, release := make(chan struct{}), make(chan struct{})
	app.Get("/record", LargeRead(RecordMemory), func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("record")
	})
	address := serve(t, app, 200, 10)
	get := func() *client { return dial(t, address).send("GET /record HTTP/1.1\r\n%s\r\n", host) }
	var reading []*client
	for range readBudget / RecordMemory {
		reading = append(reading, get())
		<-entered
	}
	if status, header, answer := get().answer(); status != 503 || header.Get("Retry-After") == "" || answer != busyAnswer {
		t.Errorf("one more answers %d %s, want 503", status, answer)
	}
	// Alerts that need more than an ordinary one take what they can get.
	for admitted := true; admitted; {
		_, admitted = budgets.admitDecoded(20_000, jsonShape{values: 500})
	}
	for range 100 {
		if _, ok := budgets.admitDecoded(4_000, jsonShape{values: 60}); !ok {
			t.Fatal("an ordinary alert is refused")
		}
	}
	close(release)
	for _, c := range reading {
		if status, _, _ := c.answer(); status != 200 {
			t.Errorf("a read answers %d", status)
		}
	}
	eventually(t, "the memory is given back", func() bool { return budgets.reads.heldNow() == 0 })
}

// Costly alerts and reads together never take the last of the memory for
// alerts, so ordinary ones are served.
func TestLargeReadsKeepRoomForAlerts(t *testing.T) {
	budgets := newBudgets().quick()
	// All that alerts other than ordinary ones may hold.
	budgets.objects.takeNow(objectBudget/4*3, objectBudget)
	app := newApp(Options{}, budgets)
	app.Get("/record", LargeRead(RecordMemory), func(c *fiber.Ctx) error { return c.SendString("record") })
	address := serve(t, app, 10, 10)
	get := func() *client { return dial(t, address).send("GET /record HTTP/1.1\r\n%s\r\n", host) }
	if status, _, _ := get().answer(); status != 503 || budgets.reads.heldNow() != 0 {
		t.Errorf("status %d with %d bytes held, want 503 and none", status, budgets.reads.heldNow())
	}
	budgets.objects.give(objectBudget / 4)
	if status, _, _ := get().answer(); status != 200 {
		t.Errorf("status %d, want 200", status)
	}
}

// Searches that take seconds leave room for the lists.
func TestSlowReadsKeepRoomForOthers(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{}, budgets)
	entered, release := make(chan struct{}), make(chan struct{})
	app.Get("/search", SlowRead(ListMemory), func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("found")
	})
	app.Get("/list", LargeRead(ListMemory), func(c *fiber.Ctx) error { return c.SendString("list") })
	address := serve(t, app, 200, 10)
	get := func(path string) *client { return dial(t, address).send("GET %s HTTP/1.1\r\n%s\r\n", path, host) }
	var searching []*client
	for range readBudget / 2 / ListMemory {
		searching = append(searching, get("/search"))
		<-entered
	}
	if status, _, _ := get("/search").answer(); status != 503 {
		t.Errorf("one more search answers %d, want 503", status)
	}
	if status, _, _ := get("/list").answer(); status != 200 {
		t.Errorf("a list answers %d, want 200", status)
	}
	close(release)
	for _, c := range searching {
		if status, _, _ := c.answer(); status != 200 {
			t.Errorf("a search answers %d", status)
		}
	}
	expectAllFree(t, budgets)
}

// alertGroup is one request with 100 alerts, as Alertmanager sends them.
func alertGroup() string {
	alert := `{"status":"firing","labels":{"alertname":"PodCrashLooping","namespace":"payments","pod":"api-5d8f7c9b6d-x2x7q","container":"api","severity":"warning","cluster":"prod","job":"kube-state-metrics","instance":"10.0.0.1:8080"},` +
		`"annotations":{"summary":"The pod restarts again and again","description":"` + strings.Repeat("x", 180) + `"},"startsAt":"2026-01-01T00:00:00Z","endsAt":"0001-01-01T00:00:00Z","fingerprint":"0123456789abcdef"}`
	return `{"receiver":"versus","status":"firing","alerts":[` + strings.TrimSuffix(strings.Repeat(alert+",", 100), ",") + `]}`
}

// While pages wait for a slow database, every alert is accepted.
func TestReadsThatHangRefuseNoAlert(t *testing.T) {
	budgets := newBudgets().quick()
	app := newApp(Options{}, budgets)
	entered, release := make(chan struct{}), make(chan struct{})
	app.Get("/record", LargeRead(RecordMemory), func(c *fiber.Ctx) error {
		entered <- struct{}{}
		<-release
		return c.SendString("record")
	})
	app.Post("/api/incidents", func(c *fiber.Ctx) error { return c.SendStatus(201) })
	address := serve(t, app, 200, 10)
	var reading []*client
	for range 2 {
		reading = append(reading, dial(t, address).send("GET /record HTTP/1.1\r\n%s\r\n", host))
		<-entered
	}
	group := alertGroup()
	if status, _, answer := dial(t, address).send("POST /api/incidents HTTP/1.1\r\n%sContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", host, len(group), group).answer(); status != 201 {
		t.Errorf("a group of 100 alerts, %d bytes, answers %d %s, want 201", len(group), status, answer)
	}

	// Many of them at once still leave room for ordinary alerts.
	shape, err := scanJSON([]byte(group), jsonLimits{depth: 32, values: 50_000})
	if err != nil || decodedCost(len(group), shape.values) < costlyAlert {
		t.Fatalf("the group has %d values, %v; want a costly one", shape.values, err)
	}
	groups := 0
	for admitted := true; admitted; groups++ {
		_, admitted = budgets.admitDecoded(len(group), shape)
	}
	if groups < 30 {
		t.Errorf("%d groups fit beside the reads, want at least 30", groups)
	}
	for range 100 {
		if _, ok := budgets.admitDecoded(4_000, jsonShape{values: 60}); !ok {
			t.Fatal("an ordinary alert is refused")
		}
	}
	if held := budgets.objects.heldNow(); held > objectBudget {
		t.Errorf("%d bytes are held, want at most %d", held, objectBudget)
	}
	close(release)
	for _, c := range reading {
		if status, _, _ := c.answer(); status != 200 {
			t.Errorf("a read answers %d", status)
		}
	}
}

// Two answers that do not fit together both arrive. The second one waits, with
// its memory counted, until the first is taken.
func TestLargeAnswerWaitsForAnother(t *testing.T) {
	budgets := newBudgets()
	budgets.answers = newAnswers(largeAnswer)
	budgets.answers.wait = hangGuard
	address, _ := answering(t, budgets)
	first := unread(t, address)
	eventually(t, "the first answer is counted", func() bool { return budgets.answers.heldNow() == largeAnswer })
	second := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host)
	eventually(t, "the second answer waits", func() bool { return budgets.reads.heldNow() == largeAnswer && budgets.objects.heldNow() == largeAnswer })
	// Without memory to wait in, the next one is refused at once.
	budgets.reads.takeNow(readBudget-largeAnswer, readBudget)
	if status, _, _ := dial(t, address).send("GET /large HTTP/1.1\r\n%s\r\n", host).answer(); status != 503 {
		t.Errorf("a third answer has status %d, want 503", status)
	}
	budgets.reads.give(readBudget - largeAnswer)
	for _, c := range []*client{first, second} {
		if status, _, body := c.answer(); status != 200 || len(body) != largeAnswer {
			t.Errorf("status %d with %d bytes, want all of it", status, len(body))
		}
	}
	expectAllFree(t, budgets)
}
