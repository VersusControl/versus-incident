package services

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/jackc/pgx/v5/pgconn"
)

// This is how one process of the simulation reaches the storage. The rows are
// kept by a real store; this file adds what a database does to a call: it waits
// for a connection, takes time, and is committed at one moment and answered at
// another. A call can fail before its commit or after it, and a commit can land
// when nobody waits for it any more.

// databaseShape is how the SQL behaves where alerts can tell. The tests of
// pkg/storage named TestDeliverySQL check the same on a real database: change
// both together.
type databaseShape struct {
	// urgentSlots is set when renewals, claims, page checks, acknowledgements
	// and withdrawals have connections that new alerts can't use.
	urgentSlots bool
	// intakeSlots is set when new alerts leave some of the slots to results.
	intakeSlots bool
	// claimMarksSeen is set when a claim is answered only after it has also
	// marked everything it left, which takes long in a large table.
	claimMarksSeen bool
	// cleansText is set when the store replaces what the database refuses in a
	// text; otherwise it returns the error of the database.
	cleansText bool
	// countsOwn is set when the count of a source has the alerts of the process
	// that asks as well, and countsWaits when it has those that wait for a page.
	countsOwn, countsWaits bool
}

var sqlShape = databaseShape{urgentSlots: true, intakeSlots: true, cleansText: true}

const (
	// markingTime is what marking a large table takes.
	markingTime = 10 * time.Second
	// claimingTime is what a claim takes there.
	claimingTime = 1500 * time.Millisecond
)

// linkState is how one process reaches the storage.
type linkState int

const (
	linkWorks linkState = iota
	linkFails           // some calls fail, before or after they did their work
	linkSlow            // every call takes seconds, but less than its limit
	linkHangs           // no call ends in time
)

// simBackend is the storage all processes share.
type simBackend interface {
	storage.Provider
	storage.PendingDeliveryStore
	storage.IncidentDeliveryStore
	// snapshot returns how to go back to the state of now.
	snapshot() (restore func())
	// tick gives the storage the time of now.
	tick()
}

// slotsOf names the connections a kind of call waits for, in this order.
func slotsOf(op string) []string {
	switch op {
	case "get", "blob":
		return nil // reads have enough of their own
	case "take":
		if sqlShape.urgentSlots { // they leave one to the others
			return []string{"checks", "urgent"}
		}
	case "hold", "claim", "ack", "count", "withdraw":
		if sqlShape.urgentSlots {
			return []string{"urgent"}
		}
	case "add":
		if sqlShape.intakeSlots {
			return []string{"intake", "shared"}
		}
	}
	return []string{"shared"}
}

// pause lets time pass, and reports false when ctx ended first.
func pause(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// takeSlot waits for a connection. Writes wait in line. Urgent calls that share
// the connections take one from the pool, which gives a free one to any of those
// that wait, so one of them among many new alerts may never get it.
func (p *simProcess) takeSlot(ctx context.Context, kind, op string) bool {
	slot := p.slots[kind]
	p.waiting.Add(1)
	defer p.waiting.Add(-1)
	for {
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		others := p.waiting.Load() - 1
		if op == "add" || op == "record" || op == "withdraw" || kind != "shared" || others <= 0 || p.world.draw(p.name+" "+op+" connection") < 1/float64(1+others) {
			return true
		}
		<-slot
		if !pause(ctx, time.Millisecond) {
			return false
		}
	}
}

// call is one storage call of the process. about names what it is for, so its
// random numbers don't depend on which call comes first.
func (p *simProcess) call(ctx context.Context, op, about string, cost time.Duration, work func(ctx context.Context) error) (err error) {
	if p.isDead() {
		return errSim
	}
	kinds := slotsOf(op)
	if op == "again" { // the same call, with a connection of its own
		began := time.Now()
		defer func() {
			p.world.notef("%s asked at %s to store again %s: %v", p.name, began.Format("05.000"), about, cmp.Or(err, errors.New("done")))
		}()
		op = "add"
	}
	w, key := p.world, p.name+" "+op+" "+about
	if began := time.Now(); op == "take" || op == "record" || op == "hold" || op == "claim" {
		defer func() {
			w.notef("%s asked at %s to %s %s: %v", p.name, began.Format("05.000"), op, about, cmp.Or(err, errors.New("done")))
		}()
	}
	writes := kinds != nil
	if writes {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, storage.IncidentCallTimeout)
		defer cancel()
	}
	for _, kind := range kinds {
		if !p.takeSlot(ctx, kind, op) {
			return ctx.Err()
		}
		defer func() { <-p.slots[kind] }()
	}
	state, healed, slower := p.linkFor(op)
	before, after := w.between(key, time.Millisecond, 20*time.Millisecond)+cost+slower, w.between(key+" answer", 0, 3*time.Millisecond)
	chance := 1.0
	switch state {
	case linkSlow:
		before, after = w.between(key, time.Second, 4200*time.Millisecond), w.between(key+" answer", 0, 400*time.Millisecond)
	case linkFails:
		before, chance = w.between(key, time.Millisecond, 200*time.Millisecond), w.draw(key+" fails")
	case linkHangs:
		select {
		case <-healed:
		case <-ctx.Done():
			if op != "add" { // a transaction does not get to its commit
				p.landLater(op, key, healed, work)
			}
			return ctx.Err()
		}
	}
	if !pause(ctx, before) {
		p.landLater(op, key, nil, work)
		return ctx.Err()
	}
	if now, healed, _ := p.linkFor(op); now == linkHangs && state != linkHangs {
		// It began to hang when the commit was on its way.
		select {
		case <-healed:
		case <-ctx.Done():
			p.landLater(op, key, healed, work)
			return ctx.Err()
		}
	}
	if chance < 0.15 {
		return errSim
	}
	if p.isDead() {
		// The statement was on its way when the process was killed.
		p.landLater(op, key, nil, work)
		return errSim
	}
	err = w.commit(ctx, work)
	if chance < 0.3 {
		return errSim
	}
	defer func() {
		// That a read worked says little, and what people do is not known to the
		// sender. A row that is missing, or there already, is half an answer: the
		// call as a whole goes on, and may still fail.
		half := op == "direct" || errors.Is(err, storage.ErrDeliveryMissing) || errors.Is(err, storage.ErrIncidentExists)
		if writes && op != "ack" && !half && ctx.Err() == nil {
			p.gotAnswer()
		}
	}()
	if op == "claim" && w.plan.largeTable && sqlShape.claimMarksSeen && !pause(ctx, markingTime) {
		passTime(5 * time.Millisecond) // until the database has given up too
	}
	if !pause(ctx, after) {
		return ctx.Err()
	}
	if p.isDead() {
		return errSim
	}
	return err
}

// commit runs the work of one call in the store. Commits have an order.
func (w *simWorld) commit(ctx context.Context, work func(ctx context.Context) error) error {
	w.storing.Lock()
	defer w.storing.Unlock()
	w.backend.tick()
	return work(ctx)
}

// landLater commits a call its caller has given up, for some of them: the
// database had it already. healed is when the database goes on. A file store
// has no such thing.
func (p *simProcess) landLater(op, key string, healed <-chan struct{}, work func(ctx context.Context) error) {
	w := p.world
	if w.plan.file || w.plan.landsNever && op == "add" || op == "get" || op == "blob" || w.draw(key+" lands") > 0.5 {
		return
	}
	go func() {
		if healed != nil {
			<-healed
		}
		for w.isFrozen() {
			passTime(100 * time.Millisecond)
		}
		within := 1500 * time.Millisecond
		if op == "add" {
			within = max(within, w.plan.landsWithin)
		}
		passTime(w.between(key+" lands in", 0, within))
		w.notef("%s lands late", key)
		_ = w.commit(context.Background(), work)
	}()
}

// refusesText is the answer of the database to text it can't keep: bytes that
// are not UTF-8, and NUL, which it does not take in JSON either.
func (w *simWorld) refusesText(texts []string, documents ...any) error {
	if w.plan.file || sqlShape.cleansText {
		return nil
	}
	for _, text := range texts {
		if !utf8.ValidString(text) || strings.Contains(text, "\x00") {
			return &pgconn.PgError{Severity: "ERROR", Code: "22021", Message: "invalid byte sequence for encoding \"UTF8\""}
		}
	}
	for _, document := range documents {
		if raw, err := json.Marshal(document); err != nil || strings.Contains(string(raw), `\u0000`) {
			return &pgconn.PgError{Severity: "ERROR", Code: "22P05", Message: "unsupported Unicode escape sequence"}
		}
	}
	return nil
}

func textsOf(result storage.IncidentDelivery) (texts []string) {
	if result.Channels != nil {
		texts = append(texts, result.Channels.Status, result.Channels.Error)
	}
	if result.OnCall != nil {
		texts = append(texts, result.OnCall.Error)
	}
	return texts
}

func (p *simProcess) ReadBlob(name string) (data []byte, err error) {
	err = p.call(context.Background(), "blob", name, 0, func(context.Context) (err error) { data, err = p.simBackend.ReadBlob(name); return err })
	return data, err
}

func (p *simProcess) GetIncident(id string) (rec *storage.IncidentRecord, err error) {
	var read *storage.IncidentRecord
	err = p.call(context.Background(), "get", p.world.titleOf(id), 0, func(context.Context) (err error) { read, err = p.simBackend.GetIncident(id); return err })
	if err != nil {
		return nil, err
	}
	return read, nil
}

func (p *simProcess) SaveIncident(rec *storage.IncidentRecord) error {
	p.world.triesToStore([]*storage.IncidentRecord{rec})
	return p.call(context.Background(), "save", p.world.titleOf(rec.ID), p.world.plan.rowCost, func(context.Context) error {
		if err := p.world.refusesText([]string{rec.Title, rec.NotifyError, rec.OnCallError}, rec.Content); err != nil {
			return err
		}
		err := p.simBackend.SaveIncident(rec)
		if err == nil {
			p.world.added(p, []*storage.IncidentRecord{rec}, nil)
		}
		return err
	})
}

func (p *simProcess) RecordIncidentDelivery(id string, result storage.IncidentDelivery) error {
	return p.call(context.Background(), "direct", p.world.titleOf(id), p.world.plan.rowCost, func(context.Context) error {
		if err := p.world.refusesText(textsOf(result)); err != nil {
			return err
		}
		return p.simBackend.RecordIncidentDelivery(id, result)
	})
}

func (p *simProcess) UpdateIncidentAck(id string, at time.Time) error {
	return p.call(context.Background(), "ack", p.world.titleOf(id), 0, func(context.Context) error {
		err := p.simBackend.UpdateIncidentAck(id, at)
		if err == nil {
			p.world.acknowledged(id)
		}
		return err
	})
}

func (p *simProcess) AddIncidents(ctx context.Context, recs []*storage.IncidentRecord, pending []*storage.PendingDelivery, hold storage.DeliveryHold) error {
	w, about := p.world, "nothing"
	for _, rec := range recs {
		w.named(rec.ID, fmt.Sprint(rec.Content["title"]))
	}
	switch {
	case len(recs) > 0:
		about = w.titleOf(recs[0].ID)
	case len(pending) > 0:
		about = w.titleOf(pending[0].IncidentID)
	}
	w.triesToStore(recs)
	var ids []string
	for _, rec := range recs {
		ids = append(ids, rec.ID)
	}
	op, done := "add", p.triesFirst(ids...)
	if hold.Again {
		op, done = "again", p.writes(true, ids...)
	}
	err := p.call(ctx, op, fmt.Sprint(about, " and ", len(recs)), time.Duration(len(recs))*w.plan.rowCost, func(ctx context.Context) error {
		for _, rec := range recs {
			if err := w.refusesText([]string{rec.Title, rec.NotifyError, rec.OnCallError}, rec.Content); err != nil {
				return err
			}
		}
		for _, left := range pending {
			if err := w.refusesText(nil, left.State); err != nil {
				return err
			}
		}
		err := p.simBackend.AddIncidents(ctx, recs, pending, hold)
		if err == nil {
			w.added(p, recs, pending)
			w.looksAtHistory(ids...)
		}
		return err
	})
	done(err)
	if err == nil {
		for _, rec := range recs {
			p.learns(rec.ID)
		}
	}
	return err
}

func (p *simProcess) ClaimDeliveries(ctx context.Context, claim storage.DeliveryClaim) ([]*storage.PendingDelivery, error) {
	w := p.world
	cost := time.Duration(0)
	if w.plan.largeTable {
		cost = claimingTime
	}
	var claimed []*storage.PendingDelivery
	var answered atomic.Bool
	p.looksAtDebts()
	err := p.call(ctx, "claim", "", cost, func(ctx context.Context) error {
		got, err := p.simBackend.ClaimDeliveries(ctx, claim)
		if err == nil {
			w.claimed(p, got)
			for _, d := range got {
				p.leaves(d.IncidentID, false)
			}
			if answered.Load() { // too late for the process to hear of it
				w.unheard(got)
			}
			claimed = got
		}
		return err
	})
	answered.Store(true)
	if err != nil {
		w.unheard(claimed)
		return nil, err
	}
	for _, d := range claimed {
		p.learns(d.IncidentID)
	}
	return claimed, nil
}

func (p *simProcess) HoldDeliveries(ctx context.Context, hold storage.DeliveryHold, ids, paged []string) (map[string]storage.DeliveryHolder, error) {
	var holders map[string]storage.DeliveryHolder
	p.asksToKeep(ids)
	err := p.call(ctx, "hold", "", 0, func(ctx context.Context) error {
		got, err := p.simBackend.HoldDeliveries(ctx, hold, ids, paged)
		if err == nil {
			p.world.touched(ids...)
			p.keeps(got)
			for id, holder := range got {
				if holder == storage.HeldByOwner {
					p.leaves(id, false)
				}
			}
			holders = got
		}
		return err
	})
	if err != nil {
		p.asksInVain(ids)
		return nil, err
	}
	for _, id := range ids {
		switch holder, ok := holders[id]; {
		case !ok && p.world.isGone(id):
			p.owes(time.Now(), true, id) // it knows now that nobody else has it
		case ok && holder != storage.HeldByOwner:
			p.isNotMine(id)
		case ok:
			p.owesResult(id) // the storage has the rest
		}
	}
	return holders, nil
}

func (p *simProcess) TakePage(ctx context.Context, hold storage.DeliveryHold, ref storage.DeliveryRef) (storage.DeliveryCheck, error) {
	var check storage.DeliveryCheck
	p.asks(ref.IncidentID)
	err := p.call(ctx, "take", p.world.titleOf(ref.IncidentID), 0, func(ctx context.Context) error {
		got, err := p.simBackend.TakePage(ctx, hold, ref)
		if err == nil {
			p.world.touched(ref.IncidentID)
			if got.Holder == storage.HeldByOwner {
				p.leaves(ref.IncidentID, false)
			}
			check = got
		}
		return err
	})
	p.questioned(ref.IncidentID, err)
	if err != nil {
		return storage.DeliveryCheck{}, err
	}
	p.wasTold(ref.IncidentID)
	if check.Holder == storage.HeldByAnother {
		p.isNotMine(ref.IncidentID)
	}
	return check, nil
}

func (p *simProcess) RecordDelivery(ctx context.Context, ref storage.DeliveryRef, result storage.IncidentDelivery, left *storage.PendingDelivery, hold storage.DeliveryHold) error {
	w, done := p.world, p.writes(false, ref.IncidentID)
	var answered atomic.Bool
	err := p.call(ctx, "record", w.titleOf(ref.IncidentID), w.plan.rowCost, func(ctx context.Context) error {
		var state any
		if left != nil {
			state = left.State
		}
		if err := w.refusesText(textsOf(result), state); err != nil {
			return err
		}
		err := p.simBackend.RecordDelivery(ctx, ref, result, left, hold)
		if err == nil && !answered.Load() { // later the process does not hear of it
			p.leaves(ref.IncidentID, left != nil && hold.For == 0)
		}
		if left != nil && hold.For == 0 {
			p.handsBack(w.titleOf(ref.IncidentID), err)
		}
		if err == nil || errors.Is(err, storage.ErrNotFound) {
			w.hasIncident(ref.IncidentID, err == nil)
			w.recorded(ref.IncidentID, left)
			w.looksAtHistory(ref.IncidentID)
		}
		return err
	})
	answered.Store(true)
	done(err)
	if err != nil {
		p.leaves(ref.IncidentID, false)
	}
	return err
}

func (p *simProcess) WithdrawIncidents(ctx context.Context, owner string, ids []string) error {
	return p.call(ctx, "withdraw", "", 0, func(ctx context.Context) error {
		err := p.simBackend.WithdrawIncidents(ctx, owner, slices.Clone(ids))
		if err == nil {
			p.world.withdraws(p, ids)
		}
		return err
	})
}

// simCounter is a store that can count its deliveries.
type simCounter interface {
	CountDeliveries(ctx context.Context, owner string, limit int) (map[string]int, error)
}

// simCountingProcess is a process whose store can.
type simCountingProcess struct{ *simProcess }

func (p simCountingProcess) CountDeliveries(ctx context.Context, owner string, limit int) (counts map[string]int, _ error) {
	err := p.call(ctx, "count", "", 0, func(ctx context.Context) error {
		if p.world.plan.crowded != nil {
			counts = p.world.countCrowd()
			return nil
		}
		got, err := p.simBackend.(simCounter).CountDeliveries(ctx, owner, limit)
		if err == nil {
			counts = got
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

// saved is the storage as the sender sees it.
func (p *simProcess) saved() storage.Provider {
	if _, ok := p.simBackend.(simCounter); ok || p.world.plan.crowded != nil {
		return simCountingProcess{p}
	}
	return p
}

// simMemory is the memory store as the storage of several processes.
type simMemory struct {
	storage.Provider
	storage.PendingDeliveryStore
	storage.IncidentDeliveryStore
}

func newSimMemory() simBackend {
	mem := storage.NewMemory()
	return simMemory{mem, mem.(storage.PendingDeliveryStore), mem.(storage.IncidentDeliveryStore)}
}

func (s simMemory) snapshot() func() { return storage.SnapshotMemory(s.Provider) }
func (s simMemory) tick()            {}

// simFile is the file store. The next process opens its directory again, so it
// knows only what is on disk.
type simFile struct {
	simBackendParts
	options storage.FileOptions
}

type simBackendParts struct {
	storage.Provider
	storage.PendingDeliveryStore
	storage.IncidentDeliveryStore
}

func newSimFile(dir string) *simFile {
	f := &simFile{options: storage.FileOptions{DataDir: dir}}
	f.reopen()
	return f
}

func (f *simFile) reopen() {
	store, err := storage.NewFile(f.options)
	if err != nil {
		panic(err)
	}
	f.simBackendParts = simBackendParts{store, store.(storage.PendingDeliveryStore), store.(storage.IncidentDeliveryStore)}
}

func (f *simFile) snapshot() func() { return func() {} }
func (f *simFile) tick()            {}
