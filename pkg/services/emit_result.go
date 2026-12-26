package services

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/textproto"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
)

// EmitResult is what became of an alert an interceptor let through.
type EmitResult struct {
	IncidentID string
	// Delivered is set when every channel of the alert has accepted it, also a
	// short version of it.
	Delivered bool
	// Partly is set when some have it, or may have it, and others do not. A send
	// that ended without an answer may have arrived. Neither is set when no
	// channel got the alert, none is set up, or it was refused before that.
	// On-call does not count.
	Partly bool
}

const (
	// maxResultCalls is how many results are given to an interceptor at the same
	// time, and maxResultsWaiting how many wait for that.
	maxResultCalls    = 8
	maxResultsWaiting = 10000
)

// emitResults gives results to interceptors, apart from the sending of alerts:
// one that is slow, or never returns, holds up only the next results.
type emitResults struct {
	mu      sync.Mutex
	waiting []func()
	calls   int
}

func (r *emitResults) add(call func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.waiting) >= maxResultsWaiting {
		logging.Debugf("incident: %d results of alerts wait for the interceptor, so the next is dropped", len(r.waiting))
		return
	}
	r.waiting = append(r.waiting, call)
	if r.calls < maxResultCalls {
		r.calls++
		safego.Go("incident: reporting what became of an alert", r.work)
	}
}

func (r *emitResults) work() {
	for call := r.next(); call != nil; call = r.next() {
		safego.Do("incident: reporting what became of an alert", call)
	}
}

func (r *emitResults) next() func() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.waiting) == 0 {
		r.calls--
		return nil
	}
	call := r.waiting[0]
	r.waiting[0] = nil
	r.waiting = r.waiting[1:]
	return call
}

// tellLocked reports the result once every channel is done. A delivery that ends
// before that is in the hands of another process, which can't report it.
func (d *alertDelivery) tellLocked() {
	if d.onResult == nil {
		return
	}
	if d.refused == nil && !d.channelsDoneLocked() {
		if d.closed {
			d.onResult = nil
		}
		return
	}
	report, result := d.onResult, d.emitResultLocked()
	d.onResult = nil
	d.sender.results.add(func() { report(result) })
}

func (d *alertDelivery) emitResultLocked() EmitResult {
	some, all := false, len(d.states) > 0 && d.missed == nil
	for _, state := range d.states {
		// A refused alert can still be on its way to a channel.
		arrived := state.done && state.err == nil
		some = some || arrived || state.unclear || state.running
		all = all && arrived
	}
	return EmitResult{IncidentID: d.id, Delivered: all, Partly: some && !all}
}

// mayHaveArrived reports whether a channel may have got the alert although its
// send ended with err. That is so when the connection was made and no answer
// came, or one that does not say it.
func mayHaveArrived(err error) bool {
	var step *net.OpError
	if errors.As(err, &step) && (step.Op == "dial" || step.Op == "proxyconnect") {
		return false
	}
	var untrusted *tls.CertificateVerificationError
	if errors.As(err, &untrusted) {
		return false
	}
	var unclear *core.UnclearError
	var transport net.Error // also any error of an HTTP client, and a deadline
	var garbled textproto.ProtocolError
	return errors.As(err, &unclear) || errors.As(err, &transport) || errors.As(err, &garbled) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errMaybeSent) || errors.Is(err, safego.ErrPanic)
}
