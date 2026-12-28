package main

import (
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/httpserver"

	"github.com/gofiber/fiber/v2"
)

// A request that is still being answered when the server stops listening can
// bring an alert, so the alerts are finished after it and the storage closes
// last.
func TestFinishWork_WaitsForTheRequestInFlight(t *testing.T) {
	app := httpserver.New(httpserver.Options{})
	entered, release := make(chan struct{}), make(chan struct{})
	var answered atomic.Bool
	app.Get("/slow", func(c *fiber.Ctx) error {
		close(entered)
		<-release
		answered.Store(true)
		return c.SendStatus(http.StatusCreated)
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 1)
	go func() {
		response, err := http.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			status <- 0
			return
		}
		_ = response.Body.Close()
		status <- response.StatusCode
	}()

	served := make(chan struct{})
	stopServing := requestStopper(app, time.Hour, served)
	go func() {
		<-entered
		stopServing()
	}()
	if err := httpserver.Serve(app, listener); err != nil {
		t.Fatal(err)
	}
	close(served)

	sending, finished := make(chan bool, 1), make(chan struct{})
	var sent, drained atomic.Bool
	go func() {
		defer close(finished)
		finishWork(stopServing, func(limit time.Duration) {
			if limit <= sendGrace || limit > requestGrace+sendGrace {
				t.Errorf("the alerts get %s, want also what the requests left", limit)
			}
			sending <- answered.Load()
			sent.Store(true)
		}, []func(){func() { drained.Store(true) }}, func() error {
			if !sent.Load() || !drained.Load() {
				t.Error("the storage closed before the work that uses it ended")
			}
			return nil
		})
	}()
	select {
	case <-sending:
		t.Fatal("the alerts were finished while a request was still being answered")
	case <-time.After(50 * time.Millisecond): // testlint:allow only gives a wrong order time to show; a right one never fails
	}
	close(release)
	if !<-sending {
		t.Fatal("the alerts were finished before the request was answered")
	}
	<-finished
	if got := <-status; got != http.StatusCreated {
		t.Fatalf("status = %d, want the request answered", got)
	}
}

// A request that never ends does not hold the process.
func TestRequestStopper_GivesUpAfterItsLimit(t *testing.T) {
	app := httpserver.New(httpserver.Options{})
	entered, release := make(chan struct{}), make(chan struct{})
	app.Get("/stuck", func(*fiber.Ctx) error { close(entered); <-release; return nil })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer close(release)
	go func() {
		if response, err := http.Get("http://" + listener.Addr().String() + "/stuck"); err == nil {
			_ = response.Body.Close()
		}
	}()
	go func() { _ = httpserver.Serve(app, listener) }()
	<-entered
	requestStopper(app, time.Millisecond, make(chan struct{}))()
}

// A signal can come just before the server listens. It still stops the server.
func TestRequestStopper_BeforeTheServerListens(t *testing.T) {
	app, served := httpserver.New(httpserver.Options{}), make(chan struct{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stopping, stopped := make(chan struct{}), make(chan struct{})
	app.Hooks().OnShutdown(func() error {
		select {
		case <-stopping:
		default:
			close(stopping)
		}
		return nil
	})
	go func() { defer close(stopped); requestStopper(app, 2*time.Minute, served)() }()
	<-stopping // the first stop found no server
	if err := httpserver.Serve(app, listener); err != nil {
		t.Fatal(err)
	}
	close(served)
	<-stopped
}

// Kubernetes kills the Pod after 30 seconds by default.
func TestStopLimit_LeavesAMargin(t *testing.T) {
	if stopLimit > 25*time.Second {
		t.Fatalf("a stop can take %s, too close to the 30 seconds a Pod has", stopLimit)
	}
}

// The AWS parts wait inside the drain budget, which the stop limit counts, so
// hung AWS work cannot push the stop past it.
func TestMain_AWSWaitFitsTheDrainBudget(t *testing.T) {
	text := mainSource(t)
	wait := strings.Index(text, "awsSurface.Wait(")
	if wait < 0 {
		t.Fatal("main no longer waits for the AWS parts before the storage closes")
	}
	budget := strings.LastIndex(text[:wait], "context.WithTimeout(context.Background(), drainGrace)")
	if budget < 0 || strings.Contains(text[budget:wait], "func()") || !strings.HasPrefix(text[wait:], "awsSurface.Wait(ctx)") {
		t.Fatal("the AWS wait is not bounded by drainGrace")
	}
	if closing := strings.Index(text, "}, store.Close)"); closing < wait {
		t.Fatal("the AWS wait does not run before the storage closes")
	}
}

// The steps are wired only in main, and nothing else shows when one is missing.
func TestMain_StopsInOrder(t *testing.T) {
	text := mainSource(t)
	at := 0
	for _, step := range []string{
		"services.ResumeSends(store)", "services.AnswerWaitingSenders()", "stopServing()", "httpserver.Listen(app, addr)", "close(served)",
		"finishWork(stopServing, services.DrainSends", "}, store.Close)",
	} {
		next := strings.Index(text[at:], step)
		if next < 0 {
			t.Fatalf("%q is missing or out of order", step)
		}
		at += next
	}
}
