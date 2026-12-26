package services

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

const (
	// maxSends is how many alerts one channel sends at the same time.
	maxSends = 16
	// steadySends is how many it sends while the channel answers quickly. A
	// large batch then stays below the rate limits of the chat services.
	steadySends = 4
	// maxSendsPerTarget leaves room for the other recipients of a channel
	// when one of them does not answer.
	maxSendsPerTarget = 12
	// maxLoads is how many alerts a channel reads from storage at the same
	// time. They take no place of a send.
	maxLoads = 32
	// maxWaitingSends bounds the alerts waiting for one channel.
	maxWaitingSends = 5000
	// laneMemory bounds the alerts a channel reads back from storage at the
	// same time.
	laneMemory = 8 << 20
)

// slowSend is how long a send runs before another one may start beside it.
var slowSend = newTimeLimit(500 * time.Millisecond)

// sendTask is one alert waiting for one channel.
type sendTask struct {
	// source is where the alert came from. Sources take turns.
	source string
	// targets are the recipients it goes to. They may be secret webhook
	// addresses, so they are never logged.
	targets []string
	// load gets what the send needs, and reports false when there is nothing
	// to send any more. nil when nothing is needed.
	load func() bool
	// apart is set for one that does not wait behind others for the same
	// recipients that have to be loaded first. While there are any of those, one
	// place is left to them.
	apart bool
	// run sends the alert. A recipient that asked for a pause gets no alert for
	// the time it returns, and then this one again.
	run func() (pause time.Duration)
	// after runs once after the last run, when the alert has left the lane.
	after func()
	// gaveWay is called instead of the rest when the lane is full and the alert
	// makes room for one of another source.
	gaveWay func()

	// since is when the alert was accepted; now when it is not set. number is
	// the order in which the tasks came.
	since  time.Time
	number uint64
}

// sendSource are the waiting alerts of one source, by recipient.
type sendSource struct {
	name    string
	waiting int
	// reserved are the places promised to alerts that are being stored.
	reserved int
	queues   []*recipientQueue
	// loading is how many of its alerts are being read, and loaded are those
	// that only wait for a place to send.
	loading int
	loaded  []*sendTask
}

// recipientQueue are the waiting alerts for the same recipients, oldest first.
type recipientQueue struct {
	key   string
	tasks []*sendTask
}

// sendLane sends the alerts of one channel. Every channel has its own, so one
// that does not answer holds up nothing else. In a lane the sources take
// turns, and for one source its recipients do. Together they have at most
// maxWaitingSends alerts, so there are no more sources than that either.
type sendLane struct {
	// places is how many alerts may wait: maxWaitingSends, or fewer in tests.
	places int
	// sends is how many it may send at the same time.
	sends  int
	memory *memoryGate
	// fresh says that what load finds out must still be true when run starts,
	// so a task is loaded only when it can run at once.
	fresh bool

	mu sync.Mutex
	// sources and the queues of each are in the order of their next turn.
	sources  []*sendSource
	waiting  int
	reserved int
	number   uint64
	// loading counts the alerts that are being read, and loaded those that only
	// wait for a place to send.
	loading, loaded, running, slow int
	// apart and waitingApart are how many of the running and of the waiting
	// ones are apart.
	apart, waitingApart int
	targets             map[string]int       // alerts being sent
	reads               map[string]int       // alerts being read, or loaded
	paused              map[string]time.Time // until when
	closed              bool
}

func newSendLane() *sendLane {
	return &sendLane{places: maxWaitingSends, sends: maxSends, memory: newMemoryGate(laneMemory), targets: map[string]int{}, reads: map[string]int{}, paused: map[string]time.Time{}}
}

func (l *sendLane) sourceLocked(name string) *sendSource {
	for _, source := range l.sources {
		if source.name == name {
			return source
		}
	}
	source := &sendSource{name: name}
	l.sources = append(l.sources, source)
	return source
}

func (l *sendLane) dropIfEmptyLocked(source *sendSource) {
	if source.waiting+source.reserved+source.loading+len(source.loaded) == 0 {
		l.sources = slices.DeleteFunc(l.sources, func(s *sendSource) bool { return s == source })
	}
}

// reserve promises a place to an alert of source that came at since. In a full
// lane the newest alert of the sources with the most makes room. When this
// source is one of them, that is one of its own if it came later, and else the
// answer is false. Each place is taken by queue or given back by cancel.
func (l *sendLane) reserve(source string, since time.Time) bool {
	gaveWay, ok := l.reservePlace(source, since)
	if gaveWay != nil {
		safego.Go("incident: an alert that made room", gaveWay.gaveWay)
	}
	return ok
}

func (l *sendLane) reservePlace(name string, since time.Time) (gaveWay *sendTask, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	source := l.sourceLocked(name)
	if l.waiting+l.reserved >= l.places {
		most := slices.MaxFunc(l.sources, func(a, b *sendSource) int { return a.waiting - b.waiting }).waiting
		if most > source.waiting+source.reserved {
			gaveWay = l.takeNewestLocked(func(s *sendSource) bool { return s.waiting == most }, time.Time{}.Add(-1))
		} else {
			gaveWay = l.takeNewestLocked(func(s *sendSource) bool { return s == source }, since)
		}
		if gaveWay == nil {
			l.dropIfEmptyLocked(source)
			return nil, false
		}
		source = l.sourceLocked(name)
	}
	source.reserved++
	l.reserved++
	return gaveWay, true
}

// takeNewestLocked takes the newest alert of the sources that match, if it came
// after since.
func (l *sendLane) takeNewestLocked(match func(*sendSource) bool, since time.Time) *sendTask {
	var from *sendSource
	var in *recipientQueue
	at := 0
	for _, source := range l.sources {
		if !match(source) {
			continue
		}
		for _, queue := range source.queues {
			// One that is sent again after a pause is at the front, and one
			// taken over from another process is older than its place.
			last := len(queue.tasks) - 1
			if in == nil || queue.tasks[last].isNewer(in.tasks[at]) {
				from, in, at = source, queue, last
			}
		}
	}
	if in == nil || !in.tasks[at].since.After(since) {
		return nil
	}
	return l.takeLocked(from, in, at)
}

func (t *sendTask) isNewer(other *sendTask) bool {
	return cmp.Or(t.since.Compare(other.since), cmp.Compare(t.number, other.number)) > 0
}

// takeLocked removes one waiting task and what is empty after that.
func (l *sendLane) takeLocked(source *sendSource, queue *recipientQueue, at int) *sendTask {
	task := queue.tasks[at]
	queue.tasks = slices.Delete(queue.tasks, at, at+1)
	if len(queue.tasks) == 0 {
		source.queues = slices.DeleteFunc(source.queues, func(q *recipientQueue) bool { return q == queue })
	}
	source.waiting--
	l.waiting--
	if task.apart {
		l.waitingApart--
	}
	l.dropIfEmptyLocked(source)
	return task
}

func (l *sendLane) cancel(name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.unreserveLocked(l.sourceLocked(name))
}

func (l *sendLane) unreserveLocked(source *sendSource) {
	source.reserved--
	l.reserved--
	l.dropIfEmptyLocked(source)
}

// queue puts task on a reserved place.
func (l *sendLane) queue(task *sendTask) {
	l.mu.Lock()
	defer l.mu.Unlock()
	source := l.sourceLocked(task.source)
	l.number++
	task.number = l.number
	if task.since.IsZero() {
		task.since = time.Now()
	}
	l.waitLocked(source, task, false)
	l.unreserveLocked(source)
	l.startLocked()
}

func (l *sendLane) waitLocked(source *sendSource, task *sendTask, first bool) {
	key := strings.Join(task.targets, "\n")
	if task.apart {
		key = "apart\n" + key
	}
	at := slices.IndexFunc(source.queues, func(q *recipientQueue) bool { return q.key == key })
	if at < 0 {
		at = len(source.queues)
		source.queues = append(source.queues, &recipientQueue{key: key})
	}
	queue := source.queues[at]
	if first {
		queue.tasks = slices.Insert(queue.tasks, 0, task)
	} else {
		queue.tasks = append(queue.tasks, task)
	}
	source.waiting++
	l.waiting++
	if task.apart {
		l.waitingApart++
	}
}

// add is reserve and queue in one.
func (l *sendLane) add(task *sendTask) bool {
	if !l.reserve(task.source, task.since) {
		return false
	}
	l.queue(task)
	return true
}

// close stops the lane: what waits is not sent any more.
func (l *sendLane) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.sources, l.loaded, l.waiting, l.waitingApart, l.reserved = nil, 0, 0, 0, 0
}

func (l *sendLane) startLocked() {
	if l.closed {
		return
	}
	for l.running < min(l.sends, steadySends+l.slow) {
		task := l.nextToSendLocked()
		if task == nil {
			break
		}
		l.running++
		if task.apart {
			l.apart++
		}
		safego.Go("incident: sending an alert", func() { l.send(task) })
	}
	// What is read next waits for a send that ends, so reading stays ahead of
	// sending by a few alerts only.
	for l.loading+l.loaded < l.loadsLocked() {
		task := l.nextToLoadLocked()
		if task == nil {
			return
		}
		safego.Go("incident: reading an alert", func() { l.read(task) })
	}
}

// apartLocked is how many tasks that are apart may run at the same time.
func (l *sendLane) apartLocked() int {
	most := min(l.sends, steadySends+l.slow, maxSendsPerTarget)
	if l.waiting-l.waitingApart+l.loading+l.loaded > 0 {
		most--
	}
	return most
}

func (l *sendLane) loadsLocked() int {
	if l.fresh {
		return min(l.sends, steadySends+l.slow) - l.running
	}
	return maxLoads
}

// nextToSendLocked takes the next task whose turn it is and that is ready to be
// sent. The source goes to the end of its row with that, so the sources take
// turns whether their alerts had to be read or not.
func (l *sendLane) nextToSendLocked() *sendTask {
	for _, source := range l.sources {
		task := l.readyLocked(source)
		if task == nil {
			continue
		}
		if slices.Contains(l.sources, source) {
			l.sources = append(slices.DeleteFunc(l.sources, func(s *sendSource) bool { return s == source }), source)
		}
		for _, target := range task.targets {
			l.targets[target]++
		}
		return task
	}
	return nil
}

// readyLocked takes the next task of a source that can be sent now. What was
// read comes first, because its turn came earlier.
func (l *sendLane) readyLocked(source *sendSource) *sendTask {
	for i, task := range source.loaded {
		if l.hasRoomLocked(task) {
			source.loaded = slices.Delete(source.loaded, i, i+1)
			l.loaded--
			lower(l.reads, task.targets)
			l.dropIfEmptyLocked(source)
			return task
		}
	}
	for _, queue := range source.queues {
		if task := queue.tasks[0]; task.load == nil && l.hasRoomLocked(task) && (!task.apart || l.apart < l.apartLocked()) {
			return l.takeTurnLocked(source, queue)
		}
	}
	return nil
}

// takeTurnLocked takes the first task of a recipient, who goes to the end of the
// row of its source.
func (l *sendLane) takeTurnLocked(source *sendSource, queue *recipientQueue) *sendTask {
	source.queues = append(slices.DeleteFunc(source.queues, func(q *recipientQueue) bool { return q == queue }), queue)
	return l.takeLocked(source, queue, 0)
}

// nextToLoadLocked takes the next task to read: one of the source that has the
// fewest read already, and of those the one whose turn to send comes first.
func (l *sendLane) nextToLoadLocked() *sendTask {
	var from *sendSource
	var in *recipientQueue
	for _, source := range l.sources {
		if from != nil && source.loading+len(source.loaded) >= from.loading+len(from.loaded) {
			continue
		}
		at := slices.IndexFunc(source.queues, func(q *recipientQueue) bool { return l.mayLoadLocked(q.tasks[0]) })
		if at >= 0 {
			from, in = source, source.queues[at]
		}
	}
	if from == nil {
		return nil
	}
	from.loading++
	l.loading++
	task := l.takeTurnLocked(from, in)
	for _, target := range task.targets {
		l.reads[target]++
	}
	return task
}

// mayLoadLocked reports whether a task has to be read, and may be: there is no
// use in reading more for a recipient than it can get next. In a fresh lane that
// is what it can get at once.
func (l *sendLane) mayLoadLocked(task *sendTask) bool {
	return task.load != nil && !slices.ContainsFunc(task.targets, func(target string) bool {
		ahead := l.reads[target]
		if l.fresh {
			ahead += l.targets[target]
		}
		return ahead >= maxSendsPerTarget || !l.paused[target].IsZero()
	})
}

// hasRoomLocked reports whether each recipient of task may get another send.
func (l *sendLane) hasRoomLocked(task *sendTask) bool {
	return !slices.ContainsFunc(task.targets, func(target string) bool {
		return l.targets[target] >= maxSendsPerTarget || !l.paused[target].IsZero()
	})
}

// lower takes one off for each target.
func lower(counts map[string]int, targets []string) {
	for _, target := range targets {
		if counts[target]--; counts[target] <= 0 {
			delete(counts, target)
		}
	}
}

func (l *sendLane) read(task *sendTask) {
	proceed := false
	defer func() {
		if !l.wasRead(task, proceed) {
			finishTask(task)
		}
	}()
	proceed = task.load()
}

// wasRead gives the place back and reports whether the task goes on.
func (l *sendLane) wasRead(task *sendTask, proceed bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loading--
	if l.closed {
		return false
	}
	source := l.sourceLocked(task.source)
	source.loading--
	if proceed && l.fresh && !l.canStartLocked(task) {
		// What was read may not be true any more when it can be sent, so it is
		// read again then.
		lower(l.reads, task.targets)
		l.waitLocked(source, task, true)
	} else if proceed {
		source.loaded = append(source.loaded, task)
		l.loaded++
	} else {
		lower(l.reads, task.targets)
		l.dropIfEmptyLocked(source)
	}
	l.startLocked()
	return proceed
}

// canStartLocked reports whether a task that was read can be sent at once.
func (l *sendLane) canStartLocked(task *sendTask) bool {
	return l.running < min(l.sends, steadySends+l.slow) && l.hasRoomLocked(task)
}

func finishTask(task *sendTask) {
	if task.after != nil {
		safego.Do("incident: after sending an alert", task.after)
	}
}

func (l *sendLane) send(task *sendTask) {
	ended, slow, pause := false, false, time.Duration(0)
	timer := safego.AfterFunc(slowSend.get(), "incident: sending an alert", func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if !ended {
			slow = true
			l.slow++
			l.startLocked()
		}
	})
	leave := func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		ended = true
		l.running--
		if task.apart {
			l.apart--
		}
		if slow {
			l.slow--
		}
		lower(l.targets, task.targets)
		again := pause > 0 && !l.closed
		if again {
			l.pauseLocked(task.targets, pause)
			l.waitLocked(l.sourceLocked(task.source), task, true)
		}
		l.startLocked()
		return again
	}
	defer func() {
		timer.Stop()
		if !leave() {
			finishTask(task)
		}
	}()
	pause = task.run()
}

// pauseLocked sends nothing to targets for a while.
func (l *sendLane) pauseLocked(targets []string, pause time.Duration) {
	until := time.Now().Add(pause)
	for _, target := range targets {
		if until.After(l.paused[target]) {
			l.paused[target] = until
		}
	}
	safego.AfterFunc(pause, "incident: sending after a pause", func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, target := range targets {
			if !l.paused[target].After(until) {
				delete(l.paused, target)
			}
		}
		l.startLocked()
	})
}

// memoryGate shares an amount of memory between tasks. One that needs more
// than all of it runs alone.
type memoryGate struct {
	size int64
	// left is what tasks that need more than large leave to the others. The
	// first may use all of it.
	large, left int64

	mu    sync.Mutex
	held  int64
	freed sync.Cond
}

func newMemoryGate(size int64) *memoryGate {
	g := &memoryGate{size: size}
	g.freed.L = &g.mu
	return g
}

// newKeptGate is the gate for alerts that are kept until they are sent.
func newKeptGate() *memoryGate {
	g := newMemoryGate(keptMemory)
	g.large, g.left = largeCost, keptMemory/4
	return g
}

// take waits for need bytes and returns how to give them back.
func (g *memoryGate) take(need int64) (release func()) {
	need = min(need, g.size)
	g.mu.Lock()
	defer g.mu.Unlock()
	for g.held+need > g.size {
		g.freed.Wait()
	}
	return g.takeLocked(need)
}

// tryTake is take without waiting. An amount larger than all of it never fits.
func (g *memoryGate) tryTake(need int64) (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	size := g.size
	if g.left > 0 && need > g.large && g.held > 0 {
		size -= g.left
	}
	if g.held+need > size {
		return nil, false
	}
	return g.takeLocked(need), true
}

func (g *memoryGate) takeLocked(need int64) (release func()) {
	g.held += need
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.held -= need
		g.freed.Broadcast()
	}
}
