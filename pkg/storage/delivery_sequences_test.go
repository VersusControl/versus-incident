package storage

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// The stores have to agree on every answer, because the simulation of alert
// delivery in pkg/services runs on the memory store and stands for the
// database.

// deliveryScript does the same random calls to one store as to another.
type deliveryScript struct {
	store  PendingDeliveryStore
	saved  Provider
	random *rand.Rand
	org    string
	ids    []string
	// unpaged are those without a page: they never wait for one.
	unpaged map[string]bool
}

func errorName(err error) string {
	for name, known := range map[string]error{
		"exists": ErrIncidentExists, "delivery exists": ErrDeliveryExists, "missing": ErrDeliveryMissing, "taken": ErrDeliveryTaken, "not found": ErrNotFound,
	} {
		if errors.Is(err, known) {
			return name
		}
	}
	var news DeliveryDoneElsewhere
	if errors.As(err, &news) {
		return fmt.Sprintf("done elsewhere: %v paged=%v", news.Sent, news.Paged)
	}
	if err != nil {
		return "failed: " + err.Error()
	}
	return "ok"
}

func (s *deliveryScript) one(of ...time.Duration) time.Duration { return of[s.random.IntN(len(of))] }

// hold is long, over already or for no time, so no call depends on how fast
// the test runs.
func (s *deliveryScript) hold(owner string) DeliveryHold {
	return DeliveryHold{Owner: owner, For: s.one(time.Hour, time.Hour, time.Hour, 0, -time.Minute)}
}

// renewal is a hold as those who renew or page use it: never for no time.
func (s *deliveryScript) renewal(owner string) DeliveryHold {
	return DeliveryHold{Owner: owner, For: s.one(time.Hour, time.Hour, -time.Minute)}
}

func (s *deliveryScript) pick() string { return s.ids[s.random.IntN(len(s.ids))] }

func (s *deliveryScript) some() (ids []string) {
	for _, id := range s.ids {
		if s.random.IntN(2) == 0 {
			ids = append(ids, id)
		}
	}
	return ids
}

// sent are channels that have an alert, one of them not set up for it.
func (s *deliveryScript) sent() []string {
	return [][]string{{}, {"lark"}, {"lark", "teams"}}[s.random.IntN(3)]
}

// left is what a sender could have left to do for id.
func (s *deliveryScript) left(id string) *PendingDelivery {
	left := &PendingDelivery{DeliveryRef: refOf(id), OrgID: s.org, Step: []DeliveryStep{StepSending, StepWaiting, StepPaging}[s.random.IntN(3)],
		State: DeliveryState{Share: "a", Channels: []DeliveryChannel{{Name: "lark", Done: s.random.IntN(2) == 0, Error: []string{"", "it was not there"}[s.random.IntN(2)]}}}}
	in := s.one(-time.Hour, time.Hour)
	if left.Step == StepPaging {
		in = -time.Hour // its turn has come
	}
	if s.unpaged[id] || left.Step == StepSending && s.random.IntN(2) == 0 {
		left.Step, s.unpaged[id] = StepSending, true
		return left
	}
	left.PageIn = &in
	return left
}

// step does one call and returns what came out of it.
func (s *deliveryScript) step(ctx context.Context) string {
	owner := []string{"one", "two", "three"}[s.random.IntN(3)]
	kind := s.random.IntN(16)
	if kind < 3 || len(s.ids) == 0 {
		id := fmt.Sprintf("%s-%d", s.org, len(s.ids))
		if len(s.ids) > 0 && s.random.IntN(5) == 0 {
			id = s.pick()
		} else {
			s.ids = append(s.ids, id)
		}
		left := s.left(id)
		rec := &IncidentRecord{ID: id, OrgID: s.org, Title: "disk full", NotifyStatus: "pending", CreatedAt: time.Now()}
		return "add " + errorName(s.store.AddIncidents(ctx, []*IncidentRecord{rec}, []*PendingDelivery{left}, s.hold(owner)))
	}
	switch kind {
	case 3, 4, 5:
		claim := DeliveryClaim{OrgID: s.org, Hold: s.hold(owner), Pages: 100, Sends: 100 * s.random.IntN(2),
			HandedOver: s.random.IntN(4) == 0, GiveUpAfter: 100 * time.Hour}
		got, err := s.store.ClaimDeliveries(ctx, claim)
		lines := make([]string, len(got))
		for i, d := range got {
			lines[i] = strings.TrimPrefix(d.ID, s.org) + describeLeft(d)
		}
		slices.Sort(lines)
		return fmt.Sprintf("%s claims up to %d pages and %d sends, handed over only %v: %s %v", owner, claim.Pages, claim.Sends, claim.HandedOver, errorName(err), lines)
	case 6, 7:
		ids := s.some()
		paged := slices.DeleteFunc(slices.Clone(ids), func(string) bool { return s.random.IntN(4) > 0 })
		hold := s.renewal(owner)
		for _, id := range s.some() {
			if s.random.IntN(3) == 0 {
				hold.Facts = append(hold.Facts, DeliveryFact{ID: id, Sent: s.sent(), Paged: s.random.IntN(3) == 0})
			}
		}
		holders, err := s.store.HoldDeliveries(ctx, hold, ids, paged)
		lines := []string{}
		for id, holder := range holders {
			lines = append(lines, fmt.Sprint(strings.TrimPrefix(id, s.org), "=", holder))
		}
		slices.Sort(lines)
		return fmt.Sprintf("%s holds: %s %v", owner, errorName(err), lines)
	case 8, 9:
		id := s.pick()
		check, err := s.store.TakePage(ctx, s.renewal(owner), refOf(id))
		return fmt.Sprintf("%s takes the page of %s: %s %d paged=%v acked=%v resolved=%v %q", owner, id[len(s.org):], errorName(err), check.Holder, check.Paged, check.Acked, check.Resolved, check.Status)
	case 10, 11, 12, 13:
		id := s.pick()
		var left *PendingDelivery
		if s.random.IntN(3) > 0 {
			left = s.left(id)
		}
		result := IncidentDelivery{Channels: &ChannelDelivery{Enabled: []string{"lark"}, Notified: s.sent(), Status: fmt.Sprint("status-", s.random.IntN(100))}}
		if s.random.IntN(2) == 0 {
			result.OnCall = &OnCallDelivery{Triggered: true}
		}
		step := "nothing"
		if left != nil {
			step = string(left.Step)
		}
		return fmt.Sprintf("%s records for %s, left is %s: %s", owner, id[len(s.org):], step, errorName(s.store.RecordDelivery(ctx, refOf(id), result, left, s.hold(owner))))
	case 14:
		id := s.pick()
		return fmt.Sprintf("%s withdraws %s: %s", owner, id[len(s.org):], errorName(s.store.WithdrawIncidents(ctx, owner, []string{id})))
	}
	id := s.pick()
	return fmt.Sprintf("%s is acknowledged: %s", id[len(s.org):], errorName(s.saved.UpdateIncidentAck(id, time.Now())))
}

func describeLeft(d *PendingDelivery) string {
	page := "no page"
	if d.PageIn != nil {
		page = map[bool]string{true: "page due", false: "page later"}[*d.PageIn <= time.Second]
	}
	return fmt.Sprintf(" step=%s %s late=%v channels=%v told paged=%v", d.Step, page, d.Late, d.State.Channels, d.State.ToldPaged)
}

func (s *deliveryScript) incidents() (lines []string) {
	for _, id := range s.ids {
		rec, err := s.saved.GetIncident(id)
		if err != nil {
			lines = append(lines, id[len(s.org):]+" "+errorName(err))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %q %v on-call=%v acked=%v", id[len(s.org):], rec.NotifyStatus, rec.ChannelsEnabled, rec.OnCallTriggered, rec.AckedAt != nil))
	}
	return lines
}

func TestDeliveryStores_GiveTheSameAnswers(t *testing.T) {
	const scripts, steps = 40, 60
	first := rand.Uint64()
	histories := map[string][][]string{}
	for name, store := range deliveryStores(t) {
		for i := range uint64(scripts) {
			seed := i
			if i >= scripts/2 {
				seed = first + i
			}
			s := &deliveryScript{store: store.(PendingDeliveryStore), saved: store, random: rand.New(rand.NewPCG(seed, 0)), org: testOrg(), unpaged: map[string]bool{}}
			history := []string{fmt.Sprint("seed ", seed)}
			for range steps {
				history = append(history, s.step(t.Context()))
			}
			histories[name] = append(histories[name], append(history, s.incidents()...))
		}
	}
	expected := histories["memory"]
	for name, got := range histories {
		for i := range got {
			if slices.Equal(got[i], expected[i]) {
				continue
			}
			n := 0
			for n < min(len(got[i]), len(expected[i])) && got[i][n] == expected[i][n] {
				n++
			}
			t.Errorf("%s and memory differ at step %d of %s\n%s\n%s: %s\nmemory: %s", name, n, got[i][0],
				strings.Join(got[i][max(0, n-12):n], "\n"), name, got[i][min(n, len(got[i])-1)], expected[i][min(n, len(expected[i])-1)])
			break
		}
	}
}
