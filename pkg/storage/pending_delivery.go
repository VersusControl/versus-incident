package storage

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"
)

// IncidentCallTimeout bounds one incident read or write on a store that
// answers over the network, waiting for a connection included.
const IncidentCallTimeout = 5 * time.Second

var (
	// ErrIncidentNotStored is part of the error of an alert that was not sent
	// because the storage did not take its incident.
	ErrIncidentNotStored = errors.New("storage: the incident was not stored")
	// ErrIncidentExists refuses a new incident whose ID is taken.
	ErrIncidentExists = errors.New("storage: an incident with this ID exists already")
	// ErrDeliveryExists refuses a delivery whose ID is taken, and a second page
	// for an incident that still waits for one.
	ErrDeliveryExists = errors.New("storage: the incident has a delivery already")
	// ErrHistoryFull refuses a new incident when the ones that still wait to
	// be sent use all the room of the history.
	ErrHistoryFull = errors.New("storage: the incidents that wait to be sent use all of storage.file.max_history_bytes")
	// ErrDeliveryTaken refuses the result of a process that no longer has the
	// delivery: another one works on it.
	ErrDeliveryTaken = errors.New("storage: another process has the delivery")
	// ErrTooManyWrites refuses new incidents that got no turn to be written,
	// because too many others were waiting for one.
	ErrTooManyWrites = errors.New("storage: too many new incidents wait to be written")
	// ErrDeliveryMissing says that there is no such delivery: it is done, or
	// the storage lost it.
	ErrDeliveryMissing = errors.New("storage: there is no such delivery")
)

// DeliveryStep is how far a delivery has come. The only moves are from sending
// to waiting or paging, from waiting to paging, and from each to the end, where
// the delivery is removed.
type DeliveryStep string

const (
	// StepSending is a delivery with a channel that has no result yet. One
	// process has it.
	StepSending DeliveryStep = "sending"
	// StepWaiting is one with nothing left but a page that is not due yet.
	// Nobody has it, and any process may take it when the page is due.
	StepWaiting DeliveryStep = "waiting"
	// StepPaging is one whose page is due. One process has it.
	StepPaging DeliveryStep = "paging"
)

// DeliveryRef names a delivery. An incident that is sent again before the first
// delivery is done has two.
type DeliveryRef struct{ ID, IncidentID string }

// PendingDelivery is what is still to be done for a stored incident.
type PendingDelivery struct {
	DeliveryRef
	OrgID string
	Step  DeliveryStep
	State DeliveryState
	// PageIn is the time until on-call is to be paged, negative when that is
	// over; nil when no page is left. It is relative, so the store's clock
	// decides and not the one of the process.
	PageIn *time.Duration
	// Queued is set while a channel that can be reached still has to get the
	// alert. CountDeliveries counts these.
	Queued bool
	// Crashes is how often a process was gone while it was sending the alert.
	// Whoever sends one that was Abandoned writes one more before that, and
	// takes it off afterwards.
	Crashes int
	// Version goes up with every write of the State. RecordDelivery refuses one
	// that is older than what is stored: it was under way for too long.
	Version int64

	// Only claims fill in the rest. Late is set when nobody had the delivery
	// for longer than DeliveryClaim.GiveUpAfter, and Unreadable when State can't
	// be read. Abandoned is set for an alert that still has to be sent and whose
	// owner was gone without handing it over.
	Late, Unreadable, Abandoned bool
	// Own is set for one that the claiming process stored itself, when no other
	// had it since.
	Own bool
}

// DeliveryState is the stored part of a PendingDelivery. It names channels and
// configured targets and never holds a credential or a webhook address.
type DeliveryState struct {
	// Routing are the targets the alert chose, as parameters.
	Routing map[string]string `json:"routing,omitempty"`
	// Share is the part of the queues the alert counts for.
	Share string `json:"share,omitempty"`
	// DeliveryID names a detection notification in every attempt to send it.
	DeliveryID  string            `json:"delivery_id,omitempty"`
	Resolved    bool              `json:"resolved,omitempty"`
	AutoResolve bool              `json:"auto_resolve,omitempty"`
	Channels    []DeliveryChannel `json:"channels,omitempty"`
	// MissingSince is since when Channels may not be all, because the channel
	// settings can't be read. OnlyTo then names those it may go to; nil means
	// all.
	MissingSince *time.Time `json:"missing_since,omitempty"`
	OnlyTo       []string   `json:"only_to,omitempty"`
	// Missed is what the incident is to say about channels that did not get
	// the alert as they are set up.
	Missed string `json:"missed,omitempty"`
	// PageError is why on-call could not be paged. The incident has it too, but
	// may lose it when a database comes back without its last writes.
	PageError string `json:"page_error,omitempty"`
	// UnclearEnd is set when a process ended without a word while it had the
	// alert, and may have been sending it. PendingDelivery.Crashes has the ends
	// after that one.
	UnclearEnd bool `json:"unclear_end,omitempty"`
	// Large is set for an alert with a lot of text, which waits apart from others.
	Large bool `json:"large,omitempty"`
	// ToldSent and ToldPaged are what the storage was told with a DeliveryFact
	// and no written result says yet. Only the store writes them.
	ToldSent  []string `json:"told_sent,omitempty"`
	ToldPaged bool     `json:"told_paged,omitempty"`
}

// DeliveryFact says what a process has done for a delivery: the channels that
// have the alert, and that on-call was paged. It holds whoever has the delivery
// by now, and whatever else is stored.
type DeliveryFact struct {
	ID    string   `json:"id"`
	Sent  []string `json:"sent"`
	Paged bool     `json:"paged"`
}

func (f DeliveryFact) isEmpty() bool { return len(f.Sent) == 0 && !f.Paged }

// factOf is what a result says was done. One that waits for its page counts as
// triggered before anybody was paged.
func factOf(id string, result IncidentDelivery, left *PendingDelivery) DeliveryFact {
	fact := DeliveryFact{ID: id, Sent: []string{}}
	if result.Channels != nil {
		fact.Sent = append(fact.Sent, result.Channels.Notified...)
	}
	fact.Paged = (left == nil || left.PageIn == nil) && result.OnCall != nil && result.OnCall.Triggered && result.OnCall.Error == ""
	return fact
}

// DeliveryDoneElsewhere is the error for a result that does not have all the
// storage was told. The process still has the delivery. It takes over what the
// error says and writes its result again.
type DeliveryDoneElsewhere struct{ DeliveryFact }

func (DeliveryDoneElsewhere) Error() string {
	return "storage: another process has done a part of the delivery"
}

// notIn is what of the facts the storage was told a result does not have.
func (s DeliveryState) notIn(result DeliveryFact) DeliveryFact {
	news := DeliveryFact{ID: result.ID, Paged: s.ToldPaged && !result.Paged}
	for _, name := range s.ToldSent {
		if !slices.Contains(result.Sent, name) && !slices.Contains(news.Sent, name) {
			news.Sent = append(news.Sent, name)
		}
	}
	return news
}

// sent are the channels that have the alert, by a written result.
func (s DeliveryState) sent() (names []string) {
	for _, channel := range s.Channels {
		if channel.Done && channel.Error == "" {
			names = append(names, channel.Name)
		}
	}
	return names
}

// withTold is the state for whoever takes the delivery over, with the channels
// that have the alert by what the storage was told.
func (s DeliveryState) withTold() DeliveryState {
	s.Channels = slices.Clone(s.Channels)
	for _, name := range s.ToldSent {
		i := slices.IndexFunc(s.Channels, func(channel DeliveryChannel) bool { return channel.Name == name })
		if i < 0 {
			i = len(s.Channels)
			s.Channels = append(s.Channels, DeliveryChannel{Name: name})
		}
		s.Channels[i].Done, s.Channels[i].Error = true, ""
	}
	return s
}

// DeliveryChannel is one channel of the alert, with its result once Done.
type DeliveryChannel struct {
	Name  string `json:"name"`
	Done  bool   `json:"done,omitempty"`
	Error string `json:"error,omitempty"`
	// Note is ChannelDelivery.Notes for this channel.
	Note string `json:"note,omitempty"`
	// FromFile is set for a channel that has its settings from the config file
	// only because the saved ones could not be read.
	FromFile bool `json:"from_file,omitempty"`
}

// DeliveryHold says who works on a delivery and for how long nobody else may. A
// hold for no time hands the delivery to whoever claims it next.
type DeliveryHold struct {
	Owner string
	For   time.Duration
	// Running is how long the process has been running. A call of one that ran
	// all the time since the last call of any says that nothing was missed.
	Running time.Duration
	// Again is set when alerts are added that were accepted before. New ones
	// leave some of the connections to them.
	Again bool
	// Refused is set for alerts that the owner refused after it had asked to
	// store them. Those that another process had since then are not touched, and
	// count as held by another.
	Refused bool
	// Facts are noted by HoldDeliveries, for deliveries of any owner. A delivery
	// has no page any more once on-call was paged for it.
	Facts []DeliveryFact
}

// DeliveryClaim says what a process takes over.
type DeliveryClaim struct {
	// OrgID takes only the deliveries of one organization. Empty takes all:
	// whoever stored an alert, it has to be sent.
	OrgID string
	Hold  DeliveryHold
	// Pages is how many deliveries with a due page to take at most, and Sends
	// how many others.
	Pages, Sends int
	// NoSendsOf are the sources that none of the others are taken from.
	NoSendsOf []string
	// HandedOver takes only what a process that stopped has handed over, and
	// nothing late. The rest may still be in the hands of a process that could
	// not reach the store.
	HandedOver bool
	// GiveUpAfter is how long no process may have been running, after a
	// delivery was due, before that is late. A backlog of processes that run
	// makes nothing late.
	GiveUpAfter time.Duration
}

// deliveryWatch is when a process last looked for deliveries, for a store that
// one process has for itself. What was due before lateBefore is late.
type deliveryWatch struct{ seenAt, lateBefore time.Time }

// claimed notes a claim now.
func (w *deliveryWatch) claimed(now time.Time, claim DeliveryClaim) {
	started := now.Add(-claim.Hold.Running)
	switch tooOld := started.Add(-claim.GiveUpAfter); {
	case !w.seenAt.IsZero() && w.seenAt.Before(tooOld):
		w.lateBefore = tooOld
	case w.lateBefore.After(now):
		w.lateBefore = time.Time{} // the clock went back
	}
	w.seenAt = now
}

// held notes another call, which says nothing about the time before the
// process started: the next claim still has to judge that.
func (w *deliveryWatch) held(now time.Time, hold DeliveryHold) {
	if !w.seenAt.IsZero() && !w.seenAt.Before(now.Add(-hold.Running)) {
		w.seenAt = now
	}
}

// DeliveryHolder is who has a delivery.
type DeliveryHolder int

const (
	// HeldByNone means that there is no such delivery.
	HeldByNone DeliveryHolder = iota
	HeldByOwner
	HeldByAnother
	// HeldUntilPage is a delivery that waits for its page.
	HeldUntilPage
)

// DeliveryCheck is the answer right before on-call is paged: who has the
// delivery, and what the incident says. Status is empty when there is no
// incident.
type DeliveryCheck struct {
	Holder          DeliveryHolder
	Acked, Resolved bool
	// Paged is set when another process has paged on-call for the delivery.
	Paged    bool
	Status   string
	LastSeen *time.Time
}

func (c *DeliveryCheck) read(rec *IncidentRecord) {
	c.Acked, c.Resolved, c.Status, c.LastSeen = rec.AckedAt != nil, rec.Resolved, rec.NotifyStatus, utcPtrCopy(rec.DetectionLastSeen)
}

// PendingDeliveryStore is an optional capability that keeps, next to each new
// incident, what is still to be done for it. One process at a time has a
// delivery, so an alert is finished once, also when the process that took it is
// gone.
type PendingDeliveryStore interface {
	// AddIncidents stores new incidents together with their deliveries, all or
	// nothing. A delivery may also be for an incident that is stored already.
	AddIncidents(ctx context.Context, recs []*IncidentRecord, pending []*PendingDelivery, hold DeliveryHold) error
	// ClaimDeliveries takes deliveries nobody has. Their sources take turns.
	ClaimDeliveries(ctx context.Context, claim DeliveryClaim) ([]*PendingDelivery, error)
	// HoldDeliveries starts the time of the hold again for those the owner has,
	// and says who has each. One that was handed over is not the owner's any more,
	// also when nobody took it yet. One it does not name does not exist. paged are
	// those of ids whose page the owner has started, as with TakePage.
	HoldDeliveries(ctx context.Context, hold DeliveryHold, ids, paged []string) (map[string]DeliveryHolder, error)
	// TakePage gives the owner a delivery it has already, or one that waits for
	// its page. The time of the page has come with that, so no late result frees
	// the delivery again.
	TakePage(ctx context.Context, hold DeliveryHold, ref DeliveryRef) (DeliveryCheck, error)
	// RecordDelivery writes a result onto the incident together with what is
	// left to do: nil means nothing. The owner must have the delivery, or nobody
	// has it; else nothing is written and the answer is
	// ErrDeliveryTaken or ErrDeliveryMissing. What it says was sent or paged is
	// noted also then, as with DeliveryHold.Facts. When the storage was told more
	// than the result has, the answer is DeliveryDoneElsewhere. It is ErrNotFound when the
	// incident is gone, after dealing with the rest. The outcome of the channels
	// is written once, when the delivery stops sending: a later delivery of the
	// same incident may have put its own there since.
	RecordDelivery(ctx context.Context, ref DeliveryRef, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) error
	// WithdrawIncidents removes incidents that owner has stored, with their
	// deliveries, as if they had never been. It touches none that another process
	// had since then, also when nobody has it now. An incident that somebody
	// acknowledged stays, and only its delivery is removed.
	WithdrawIncidents(ctx context.Context, owner string, ids []string) error
}

// DeliveryCounter is an optional capability of a store that nothing else keeps
// from growing. It counts the queued deliveries of each source, up to limit in
// all, without those that owner has.
type DeliveryCounter interface {
	CountDeliveries(ctx context.Context, owner string, limit int) (map[string]int, error)
}

// DeliveryReader is an optional capability of a provider that hides some of the
// incidents whose deliveries it hands out. DeliveryIncident reads one that this
// process sends.
type DeliveryReader interface {
	DeliveryIncident(id string) (*IncidentRecord, error)
}

// DeliveryIncident reads an incident that this process sends.
func DeliveryIncident(saved Provider, id string) (*IncidentRecord, error) {
	if reader, ok := saved.(DeliveryReader); ok {
		return reader.DeliveryIncident(id)
	}
	return saved.GetIncident(id)
}

// localDelivery is a delivery of a store that one process has for itself. A
// value is replaced and never changed, so a write can read it without a lock.
type localDelivery struct {
	ID         string        `json:"id"`
	IncidentID string        `json:"incident_id"`
	OrgID      string        `json:"org_id"`
	AcceptedAt time.Time     `json:"accepted_at"`
	PageAt     *time.Time    `json:"page_at,omitempty"`
	Step       DeliveryStep  `json:"step"`
	State      DeliveryState `json:"state"`
	Queued     bool          `json:"queued,omitempty"`
	Crashes    int           `json:"crashes,omitempty"`
	Version    int64         `json:"version,omitempty"`
	// Held is set from when an owner has it until that hands it over.
	Held bool `json:"held,omitempty"`

	owner   string
	expires time.Time
	// storedBy is the process that stored it, until another one had it.
	storedBy string
	// bytes is the memory of the incident it belongs to.
	bytes int64
}

// localDeliveries are the deliveries of a store. The caller holds its lock.
type localDeliveries struct {
	byID map[string]*localDelivery
	// ofIncident counts the deliveries of each incident.
	ofIncident map[string]int
	watch      *deliveryWatch
}

func newLocalDeliveries() localDeliveries {
	return localDeliveries{byID: map[string]*localDelivery{}, ofIncident: map[string]int{}, watch: &deliveryWatch{}}
}

func (l localDeliveries) put(d *localDelivery) {
	if l.byID[d.ID] == nil {
		l.ofIncident[d.IncidentID]++
	}
	l.byID[d.ID] = d
}

func (l localDeliveries) remove(id string) {
	d := l.byID[id]
	if d == nil {
		return
	}
	delete(l.byID, id)
	if l.ofIncident[d.IncidentID]--; l.ofIncident[d.IncidentID] <= 0 {
		delete(l.ofIncident, d.IncidentID)
	}
}

// waits reports whether an incident has a delivery.
func (l localDeliveries) waits(incidentID string) bool { return l.ofIncident[incidentID] > 0 }

// refuse returns ErrDeliveryExists when one of pending can't be added.
func (l localDeliveries) refuse(pending []*PendingDelivery) error {
	for _, p := range pending {
		if l.byID[p.ID] != nil {
			return ErrDeliveryExists
		}
		if p.PageIn == nil || !l.waits(p.IncidentID) {
			continue
		}
		for _, d := range l.byID {
			if d.IncidentID == p.IncidentID && d.PageAt != nil {
				return ErrDeliveryExists
			}
		}
	}
	return nil
}

func (l localDeliveries) add(p *PendingDelivery, hold DeliveryHold, bytes int64) {
	now := time.Now().UTC()
	d := &localDelivery{ID: p.ID, IncidentID: p.IncidentID, OrgID: NormalizeOrgID(p.OrgID), AcceptedAt: now, State: p.State, Queued: p.Queued, Crashes: p.Crashes, Version: p.Version, bytes: bytes, storedBy: hold.Owner}
	if p.PageIn != nil {
		at := now.Add(*p.PageIn)
		d.PageAt = &at
	}
	d.move(p.Step, hold, now)
	l.put(d)
}

func (l localDeliveries) count(owner string, limit int) map[string]int {
	counts, total := map[string]int{}, 0
	for _, d := range l.byID {
		if !d.Queued || d.owner == owner {
			continue
		}
		if total++; total > limit {
			break
		}
		counts[d.State.Share]++
	}
	return counts
}

// move gives d to its owner, or to nobody until the page when it waits for that.
func (d *localDelivery) move(step DeliveryStep, hold DeliveryHold, now time.Time) {
	d.Step, d.owner, d.expires = step, hold.Owner, now.Add(hold.For)
	d.hadBy(hold.Owner)
	if step == StepPaging && d.PageAt != nil && d.PageAt.After(now) {
		d.PageAt = &now // its turn has come
	}
	switch {
	case step == StepWaiting && d.PageAt != nil:
		d.owner, d.expires = "", *d.PageAt
	case hold.For == 0:
		d.owner = ""
	}
	d.Held = d.owner != ""
}

// hadBy notes that owner has it, or had it.
func (d *localDelivery) hadBy(owner string) {
	if d.storedBy != owner {
		d.storedBy = ""
	}
}

// isHeldAgainst reports whether another process than owner has it.
func (d *localDelivery) isHeldAgainst(owner string) bool { return d.owner != "" && d.owner != owner }

func (d *localDelivery) pageIsDue(now time.Time) bool { return d.PageAt != nil && !d.PageAt.After(now) }

func (d *localDelivery) since() time.Time {
	if d.PageAt != nil {
		return *d.PageAt
	}
	return d.AcceptedAt
}

func (l localDeliveries) claim(claim DeliveryClaim) []*PendingDelivery {
	now := time.Now().UTC()
	tooOld := now.Add(-claim.Hold.Running - claim.GiveUpAfter)
	if claim.HandedOver {
		l.watch.held(now, claim.Hold)
	} else {
		l.watch.claimed(now, claim)
	}
	var pages, sends []*localDelivery
	for _, d := range l.byID {
		switch {
		case claim.OrgID != "" && d.OrgID != claim.OrgID || d.expires.After(now):
		case claim.HandedOver && (d.owner != "" || d.Step == StepWaiting || d.expires.Before(tooOld)):
		case d.pageIsDue(now):
			pages = append(pages, d)
		case slices.Contains(claim.NoSendsOf, d.State.Share):
		default:
			sends = append(sends, d)
		}
	}
	pages = inTurns(pages, claim.Pages, (*localDelivery).since)
	sends = inTurns(sends, claim.Sends, func(d *localDelivery) time.Time { return d.expires })
	claimed := make([]*PendingDelivery, 0, len(pages)+len(sends))
	for _, d := range slices.Concat(pages, sends) {
		p := &PendingDelivery{DeliveryRef: DeliveryRef{d.ID, d.IncidentID}, OrgID: d.OrgID, State: d.State.withTold(), Queued: d.Queued, Crashes: d.Crashes, Version: d.Version, Abandoned: d.Held && d.Step == StepSending, Late: d.expires.Before(l.watch.lateBefore)}
		taken := *d
		taken.owner, taken.expires, taken.Held = claim.Hold.Owner, now.Add(claim.Hold.For), true
		taken.hadBy(claim.Hold.Owner)
		p.Own = taken.storedBy != ""
		if taken.Step == StepWaiting {
			taken.Step = StepPaging
		}
		l.put(&taken)
		p.Step = taken.Step
		if d.PageAt != nil {
			in := d.PageAt.Sub(now)
			p.PageIn = &in
		}
		claimed = append(claimed, p)
	}
	return claimed
}

// inTurns takes the first limit of due, one of each source after the other and
// those first that have waited longest since the time from gives.
func inTurns(due []*localDelivery, limit int, from func(*localDelivery) time.Time) []*localDelivery {
	slices.SortFunc(due, func(a, b *localDelivery) int {
		return cmp.Or(from(a).Compare(from(b)), a.since().Compare(b.since()), cmp.Compare(a.ID, b.ID))
	})
	turn, seen := make(map[*localDelivery]int, len(due)), map[string]int{}
	for _, d := range due {
		seen[d.State.Share]++
		turn[d] = seen[d.State.Share]
	}
	slices.SortStableFunc(due, func(a, b *localDelivery) int { return cmp.Compare(turn[a], turn[b]) })
	return due[:min(max(limit, 0), len(due))]
}

// tell notes a fact, and reports whether it was new.
func (l localDeliveries) tell(fact DeliveryFact) bool {
	d := l.byID[fact.ID]
	if d == nil {
		return false
	}
	paged, known := fact.Paged && d.PageAt != nil, slices.Concat(d.State.ToldSent, d.State.sent())
	if !paged && (d.Step != StepSending || !slices.ContainsFunc(fact.Sent, func(name string) bool { return !slices.Contains(known, name) })) {
		return false
	}
	told := *d
	told.State.ToldSent = slices.Concat(d.State.ToldSent, fact.Sent)
	if paged {
		told.PageAt, told.State.ToldPaged = nil, true
	}
	if d.Step == StepWaiting {
		told.expires = time.Now().UTC()
	}
	if d.Step != StepSending {
		// Whoever takes it finishes it like one whose channels are done.
		told.Step, told.State.ToldSent = StepSending, slices.Concat(told.State.ToldSent, d.State.sent())
	}
	l.put(&told)
	return true
}

func (l localDeliveries) tellAll(facts []DeliveryFact) (changed bool) {
	for _, fact := range facts {
		changed = l.tell(fact) || changed
	}
	return changed
}

func (l localDeliveries) hold(hold DeliveryHold, ids, paged []string) map[string]DeliveryHolder {
	now, holders := time.Now().UTC(), make(map[string]DeliveryHolder, len(ids))
	l.watch.held(now, hold)
	isOthers := func(d *localDelivery) bool { return hold.Refused && d.storedBy != hold.Owner }
	for _, id := range paged {
		if d := l.byID[id]; d != nil && !isOthers(d) && (d.Step == StepWaiting || d.owner == hold.Owner) {
			l.takePage(hold, id)
		}
	}
	for _, id := range ids {
		switch d := l.byID[id]; {
		case d == nil:
		case isOthers(d):
			holders[id] = HeldByAnother
		case d.Step == StepWaiting:
			holders[id] = HeldUntilPage
		case d.owner != hold.Owner:
			holders[id] = HeldByAnother
		default:
			kept := *d
			kept.move(d.Step, hold, now)
			l.put(&kept)
			holders[id] = HeldByOwner
		}
	}
	return holders
}

func (l localDeliveries) isPaged(id string) bool {
	d := l.byID[id]
	return d != nil && d.State.ToldPaged
}

func (l localDeliveries) takePage(hold DeliveryHold, id string) DeliveryHolder {
	d := l.byID[id]
	switch {
	case d == nil:
		return HeldByNone
	case d.isHeldAgainst(hold.Owner):
		return HeldByAnother
	}
	taken, now := *d, time.Now().UTC()
	step := d.Step
	if step == StepWaiting {
		step = StepPaging
	}
	if d.PageAt != nil && d.PageAt.After(now) {
		taken.PageAt = &now
	}
	taken.move(step, hold, now)
	l.put(&taken)
	return HeldByOwner
}

// record notes what is left to do and returns what of result goes onto the
// incident. What a refused result says was done is noted all the same.
func (l localDeliveries) record(id string, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) (IncidentDelivery, error) {
	applied, err := l.write(id, result, left, hold)
	if err != nil {
		l.tell(factOf(id, result, left))
	}
	return applied, err
}

func (l localDeliveries) write(id string, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) (IncidentDelivery, error) {
	d := l.byID[id]
	if d != nil && !d.isHeldAgainst(hold.Owner) {
		if news := d.State.notIn(factOf(id, result, left)); !news.isEmpty() {
			return result, DeliveryDoneElsewhere{news}
		}
	}
	switch {
	case d == nil:
		return result, ErrDeliveryMissing
	case d.isHeldAgainst(hold.Owner):
		return result, ErrDeliveryTaken
	case left != nil && left.Step == StepSending && d.Step != StepSending:
		return result, ErrDeliveryTaken // it was sent already
	case left != nil && left.Version < d.Version:
		return result, ErrDeliveryTaken // a later write is there
	}
	if d.Step != StepSending {
		result.Channels = nil
	}
	if left == nil {
		l.remove(id)
		return result, nil
	}
	updated := *d
	updated.State, updated.Queued, updated.Crashes, updated.Version = left.State, left.Queued, left.Crashes, left.Version
	if left.PageIn == nil {
		updated.PageAt = nil
	}
	step, now := left.Step, time.Now().UTC()
	if d.Step == StepPaging || step == StepWaiting && d.pageIsDue(now) {
		step = StepPaging // a page that has started stays started
	}
	updated.move(step, hold, now)
	l.put(&updated)
	return result, nil
}

// RefusedLate is what an acknowledged incident says when its alert was refused
// and stored all the same.
const RefusedLate = "Versus stopped sending this alert, because it told the sender to send it again. Look for the incident that came after this one"

// withoutRefused returns what stays of the incidents when those of withdrawn
// deliveries go.
func withoutRefused(all []*IncidentRecord, withdrawn map[string]bool) []*IncidentRecord {
	kept := make([]*IncidentRecord, 0, len(all))
	for _, rec := range all {
		switch {
		case !withdrawn[rec.ID]:
		case rec.AckedAt == nil:
			continue
		case rec.NotifyStatus == "pending":
			rec = CloneIncidentRecord(rec)
			rec.NotifyStatus, rec.NotifyError = "failed", RefusedLate
		}
		kept = append(kept, rec)
	}
	return kept
}

// withdraw removes the deliveries that only owner had, and returns their
// incidents.
func (l localDeliveries) withdraw(owner string, ids []string) map[string]bool {
	incidents := map[string]bool{}
	for _, id := range ids {
		if d := l.byID[id]; d != nil && d.storedBy == owner {
			l.remove(id)
			incidents[d.IncidentID] = true
		}
	}
	return incidents
}

func (m *memoryProvider) AddIncidents(ctx context.Context, recs []*IncidentRecord, pending []*PendingDelivery, hold DeliveryHold) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, rec := range recs {
		if rec == nil || rec.ID == "" {
			return errMissingIncidentID
		}
		if slices.ContainsFunc(m.incidents, func(kept *IncidentRecord) bool { return kept.ID == rec.ID }) {
			return ErrIncidentExists
		}
	}
	if err := m.deliveries.refuse(pending); err != nil {
		return err
	}
	for _, rec := range recs {
		rec.OrgID = NormalizeOrgID(rec.OrgID)
		m.incidents = append(m.incidents, CloneIncidentRecord(rec))
	}
	for _, p := range pending {
		m.deliveries.add(p, hold, 0)
	}
	return nil
}

func (m *memoryProvider) ClaimDeliveries(_ context.Context, claim DeliveryClaim) ([]*PendingDelivery, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries.claim(claim), nil
}

func (m *memoryProvider) CountDeliveries(_ context.Context, owner string, limit int) (map[string]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deliveries.count(owner, limit), nil
}

func (m *memoryProvider) HoldDeliveries(_ context.Context, hold DeliveryHold, ids, paged []string) (map[string]DeliveryHolder, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deliveries.tellAll(hold.Facts)
	return m.deliveries.hold(hold, ids, paged), nil
}

func (m *memoryProvider) TakePage(_ context.Context, hold DeliveryHold, ref DeliveryRef) (DeliveryCheck, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	check := DeliveryCheck{Holder: m.deliveries.takePage(hold, ref.ID), Paged: m.deliveries.isPaged(ref.ID)}
	for _, rec := range m.incidents {
		if rec.ID == ref.IncidentID {
			check.read(rec)
		}
	}
	return check, nil
}

func (m *memoryProvider) RecordDelivery(_ context.Context, ref DeliveryRef, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	result, err := m.deliveries.record(ref.ID, result, left, hold)
	if err != nil {
		return err
	}
	for _, rec := range m.incidents {
		if rec.ID == ref.IncidentID {
			result.Apply(rec)
			return nil
		}
	}
	return ErrNotFound
}

func (m *memoryProvider) WithdrawIncidents(_ context.Context, owner string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	withdrawn := m.deliveries.withdraw(owner, ids)
	m.incidents = withoutRefused(m.incidents, withdrawn)
	return nil
}

// AddIncidents returns once the incidents are on disk. When they can't be
// written they are forgotten, so no later write brings them back.
func (p *fileProvider) AddIncidents(ctx context.Context, recs []*IncidentRecord, pending []*PendingDelivery, hold DeliveryHold) error {
	stored, err := storedCopies(recs)
	if err != nil {
		return err
	}
	var added *newIncidents
	if err := p.locked(func() (err error) {
		// The caller may have given up while it waited for the lock.
		if err := ctx.Err(); err != nil {
			return err
		}
		added, err = p.addLocked(stored, pending, hold)
		return err
	}); err != nil {
		return err
	}
	return p.persistAdded(added)
}

// largeIncident is the memory from which a new incident is a large one.
const largeIncident = 64 << 10

// waitingLimit is how much memory the incidents that wait to be sent may use
// with new ones of these sizes. Large ones leave a quarter to the others.
func (p *fileProvider) waitingLimit(sizes map[string]int64) int64 {
	for _, size := range sizes {
		if size > largeIncident {
			return p.maxHistoryBytes / 4 * 3
		}
	}
	return p.maxHistoryBytes
}

func (p *fileProvider) addLocked(stored []*IncidentRecord, pending []*PendingDelivery, hold DeliveryHold) (*newIncidents, error) {
	sizes := make(map[string]int64, len(stored))
	var waiting int64
	for _, rec := range stored {
		if p.incidentIndexLocked(rec.ID) >= 0 {
			return nil, ErrIncidentExists
		}
		sizes[rec.ID] = incidentBytes(rec)
	}
	if err := p.deliveries.refuse(pending); err != nil {
		return nil, err
	}
	for _, d := range pending {
		waiting += sizes[d.IncidentID]
	}
	if len(stored) > 0 && len(p.deliveries.byID) > 0 {
		for _, d := range p.deliveries.byID {
			waiting += d.bytes
		}
		if waiting > p.waitingLimit(sizes) {
			p.warnHistoryFullLocked()
			return nil, ErrHistoryFull
		}
	}
	p.incidents = append(p.incidents, stored...)
	added := &newIncidents{}
	for _, rec := range stored {
		added.incidents = append(added.incidents, rec.ID)
		p.finished[rec.ID] = time.Now().UTC()
	}
	for _, d := range pending {
		p.deliveries.add(d, hold, sizes[d.IncidentID])
		added.deliveries = append(added.deliveries, d.ID)
	}
	p.added = append(p.added, added)
	return added, nil
}

func (p *fileProvider) ClaimDeliveries(_ context.Context, claim DeliveryClaim) (claimed []*PendingDelivery, _ error) {
	err := p.locked(func() error {
		claimed = p.deliveries.claim(claim)
		return nil
	})
	if err == nil && len(claimed) > 0 {
		// The next start has to see that this process had them. They are taken
		// also when that can't be written.
		_ = p.persistIncidents()
	}
	return claimed, err
}

func (p *fileProvider) CountDeliveries(_ context.Context, owner string, limit int) (counts map[string]int, _ error) {
	err := p.locked(func() error {
		counts = p.deliveries.count(owner, limit)
		return nil
	})
	return counts, err
}

func (p *fileProvider) HoldDeliveries(_ context.Context, hold DeliveryHold, ids, paged []string) (holders map[string]DeliveryHolder, _ error) {
	told := false
	err := p.locked(func() error {
		told = p.deliveries.tellAll(hold.Facts)
		holders = p.deliveries.hold(hold, ids, paged)
		return nil
	})
	if err == nil && told {
		err = p.persistIncidents()
	}
	return holders, err
}

func (p *fileProvider) TakePage(_ context.Context, hold DeliveryHold, ref DeliveryRef) (check DeliveryCheck, _ error) {
	err := p.locked(func() error {
		check.Holder, check.Paged = p.deliveries.takePage(hold, ref.ID), p.deliveries.isPaged(ref.ID)
		if i := p.incidentIndexLocked(ref.IncidentID); i >= 0 {
			check.read(p.incidents[i])
		}
		return nil
	})
	return check, err
}

func (p *fileProvider) RecordDelivery(_ context.Context, ref DeliveryRef, result IncidentDelivery, left *PendingDelivery, hold DeliveryHold) error {
	found := false
	if err := p.locked(func() error {
		applied, err := p.deliveries.record(ref.ID, result, left, hold)
		if err != nil {
			return err
		}
		found = p.updateLocked(ref.IncidentID, applied.Apply) == nil
		if found && !p.deliveries.waits(ref.IncidentID) {
			p.finished[ref.IncidentID] = time.Now().UTC()
		}
		return nil
	}); err != nil {
		var news DeliveryDoneElsewhere
		switch {
		case errors.Is(err, ErrDeliveryMissing): // an earlier result may be in memory only
			err = cmp.Or(p.persistUnwritten(), err)
		case errors.Is(err, ErrDeliveryTaken), errors.As(err, &news): // what it says was done is new
			err = cmp.Or(p.persistIncidents(), err)
		}
		return err
	}
	if err := p.persistIncidents(); err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

func (p *fileProvider) WithdrawIncidents(_ context.Context, owner string, ids []string) error {
	none := false
	if err := p.locked(func() error {
		withdrawn := p.deliveries.withdraw(owner, ids)
		none = len(withdrawn) == 0
		p.incidents = withoutRefused(p.incidents, withdrawn)
		return nil
	}); err != nil {
		return err
	}
	if none {
		return p.persistUnwritten()
	}
	return p.persistIncidents()
}
