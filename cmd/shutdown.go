package main

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"

	"github.com/gofiber/fiber/v2"
)

// These bound the steps between the signal to stop and the exit. Kubernetes
// kills the Pod 30 seconds after the signal, unless
// terminationGracePeriodSeconds says otherwise.
const (
	// requestGrace is for the requests that are still being answered.
	requestGrace = 8 * time.Second
	// sendGrace is for the alerts still being sent once the requests are done,
	// which also get what the requests leave of their time. In its last seconds
	// those that were not sent are handed over.
	sendGrace = 15 * time.Second
	// drainGrace is for the agent, the Kubernetes connectors and the AWS
	// collectors, cost refresh and issue evaluation together, while the two
	// above run: enough for a catalog write plus the commit that follows it.
	drainGrace = 15 * time.Second
	// closeGrace is for ending the storage connections.
	closeGrace = 2 * time.Second
	// stopLimit is the longest a stop can take.
	stopLimit = max(requestGrace+sendGrace, drainGrace) + closeGrace
)

// requestStopper returns a function that stops app from taking requests and
// waits up to limit for those it is answering. Every caller waits for the same
// stop. A stop that comes before the server listens has nothing to stop, so it
// is repeated until served is closed, which says that the server has ended.
func requestStopper(app *fiber.App, limit time.Duration, served <-chan struct{}) func() {
	return sync.OnceFunc(func() {
		ctx, cancel := context.WithTimeout(context.Background(), limit)
		defer cancel()
		again := time.NewTicker(50 * time.Millisecond)
		defer again.Stop()
		for {
			if err := app.ShutdownWithContext(ctx); err != nil {
				// Usually a log or chat stream somebody left open.
				logging.Debugf("stopped before every request was answered: %v", utils.SafeErrorText(err))
			}
			select {
			case <-served:
				return
			case <-ctx.Done():
				return
			case <-again.C:
			}
		}
	})
}

// finishWork ends what still runs after the server stopped listening. The
// alerts come after the requests, which can still bring some, and the storage
// comes after everything that writes to it. sendAlerts gets the time it has.
func finishWork(stopServing func(), sendAlerts func(time.Duration), drains []func(), closeStorage func() error) {
	sendUntil := time.Now().Add(requestGrace + sendGrace)
	var running sync.WaitGroup
	for _, work := range append(drains, func() {
		stopServing()
		sendAlerts(time.Until(sendUntil))
	}) {
		running.Add(1)
		safego.Go("shutdown", func() {
			defer running.Done()
			work()
		})
	}
	running.Wait()

	ctx, closed := context.WithTimeout(context.Background(), closeGrace)
	defer closed()
	safego.Go("shutdown: closing the storage", func() {
		defer closed()
		_ = closeStorage()
	})
	<-ctx.Done()
	if ctx.Err() == context.DeadlineExceeded {
		log.Printf("the storage did not close within %s; check that it answers", closeGrace)
	}
}
