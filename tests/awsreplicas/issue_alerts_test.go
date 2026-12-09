package awsreplicas

// The issue alert tests run the AWS issue evaluator, its alert pump, the
// on-call path and the Issues list in two real server processes on one
// Postgres database. On-call pages go to a ServiceNow receiver served from
// this test process, through the harness Redis; channel messages go to the
// Lark receiver. Besides the variables issues_test.go names, they skip
// unless these are set:
//
//	AWS_ISSUES_REDIS_ADDR      host:port of a Redis the servers' on-call uses
//	AWS_ISSUES_REDIS_PASSWORD  its password
//	AWS_ISSUES_LICENSE_ORG     the organization of AWS_ISSUES_LICENSE_KEY
//	                           (Enterprise test only)

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/tests/awsreplicas/issuerule"
)

// ---- the ServiceNow receiver: one record per page ----

type pageReceiver struct {
	server        *httptest.Server
	redisHost     string
	redisPort     string
	redisPassword string

	mu      sync.Mutex
	records []string // the correlation ID (incident) of each page
}

// newPageReceiver starts the receiver, or skips the test when no Redis is
// named.
func newPageReceiver(t *testing.T) *pageReceiver {
	t.Helper()
	addr, password := os.Getenv("AWS_ISSUES_REDIS_ADDR"), os.Getenv("AWS_ISSUES_REDIS_PASSWORD")
	if addr == "" {
		t.Skip("needs AWS_ISSUES_REDIS_ADDR (and AWS_ISSUES_REDIS_PASSWORD) for the on-call path")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("AWS_ISSUES_REDIS_ADDR %q: %v", addr, err)
	}
	p := &pageReceiver{redisHost: host, redisPort: port, redisPassword: password}
	p.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var record struct {
			CorrelationID string `json:"correlation_id"`
		}
		_ = json.NewDecoder(io.LimitReader(request.Body, 1<<16)).Decode(&record)
		if request.Method != http.MethodPost || !strings.HasPrefix(request.URL.Path, "/api/now/table/") {
			http.Error(writer, "not a table insert", http.StatusNotFound)
			return
		}
		p.mu.Lock()
		p.records = append(p.records, record.CorrelationID)
		p.mu.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(writer, `{"result":{"sys_id":"0"}}`)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// config is the on-call and Redis block of a replica's config.yaml: pages
// go out at once, with no wait for an acknowledgement.
func (p *pageReceiver) config() string {
	return fmt.Sprintf(`oncall:
  enable: true
  wait_minutes: 0
  provider: servicenow
  servicenow:
    instance_url: %s
    username: versus
    password: versus-page-receiver
redis:
  host: %s
  port: %s
  password: ${REDIS_PASSWORD}
  tls: false
  db: 0
`, p.server.URL, p.redisHost, p.redisPort)
}

func (p *pageReceiver) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.records)
}

func (p *pageReceiver) all() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.records)
}

// ---- Lark messages by kind ----

type messageKinds struct {
	summaries, digests, singles []string
}

// kindsOf sorts channel messages: a first-read summary, a critical digest,
// or one alert on its own.
func kindsOf(messages []string) messageKinds {
	var out messageKinds
	for _, message := range messages {
		switch {
		case strings.Contains(message, "found on first read"):
			out.summaries = append(out.summaries, message)
		case strings.Contains(message, "critical issues opened"):
			out.digests = append(out.digests, message)
		default:
			out.singles = append(out.singles, message)
		}
	}
	return out
}

// firstReadSummary reads the issue count of a first-read summary.
var firstReadSummary = regexp.MustCompile(`(\d+) issues? found on first read`)

// firstReadCount is the number of issues a first-read summary says it
// found; -1 when it says none.
func firstReadCount(message string) int {
	match := firstReadSummary.FindStringSubmatch(message)
	if match == nil {
		return -1
	}
	n, _ := strconv.Atoi(match[1])
	return n
}

// firstReadOpened counts the issues the first read opened, in every
// organization: the real rules in the binary find more than the test rule.
func (d *database) firstReadOpened() int {
	return d.count(`SELECT count(DISTINCT issue_id) FROM aws_issue_events WHERE kind = 'opened' AND detail = 'existed when first read'`)
}

// ---- rows ----

type pendingRow struct {
	org, issue string
	firstAt    time.Time
	firstRead  bool
}

func (d *database) pendingRows(rule string) []pendingRow {
	d.t.Helper()
	rows, err := d.db.Query(`SELECT org_id, issue_id, first_at, first_read FROM aws_issue_pending WHERE rule = $1 ORDER BY org_id, issue_id`, rule)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []pendingRow
	for rows.Next() {
		var row pendingRow
		if err := rows.Scan(&row.org, &row.issue, &row.firstAt, &row.firstRead); err != nil {
			d.t.Fatal(err)
		}
		row.firstAt = row.firstAt.UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// eventAt is when an issue's first event of kind was written.
func (d *database) eventAt(issue, kind string) time.Time {
	d.t.Helper()
	var at sql.NullTime
	if err := d.db.QueryRow(`SELECT min(at) FROM aws_issue_events WHERE issue_id = $1 AND kind = $2`, issue, kind).Scan(&at); err != nil {
		d.t.Fatal(err)
	}
	return at.Time.UTC()
}

// eventDetails lists the details of an issue's events of kind.
func (d *database) eventDetails(issue, kind string) []string {
	d.t.Helper()
	rows, err := d.db.Query(`SELECT detail FROM aws_issue_events WHERE issue_id = $1 AND kind = $2 ORDER BY at, seq`, issue, kind)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var detail string
		if err := rows.Scan(&detail); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// activeIDs are the IDs of the issues the default list shows, in no order.
func (d *database) activeIDs() []string {
	d.t.Helper()
	rows, err := d.db.Query(`SELECT id FROM aws_issues WHERE state IN ('open', 'acknowledged', 'regressed') ORDER BY id`)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			d.t.Fatal(err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return out
}

// ---- cursor walks ----

type walk struct {
	ids       []string
	pages     int
	summaries []string
	slowest   time.Duration
}

// walkList reads every page of the Issues list for query, page n from
// gets[n % len(gets)], and fails on any answer other than 200.
func walkList(t *testing.T, gets []func(path string) answer, query string, limit int) walk {
	t.Helper()
	var out walk
	cursor := ""
	for page := 0; ; page++ {
		if page > 200 {
			t.Fatalf("list %q did not end within 200 pages", query)
		}
		path := "/api/admin/aws/issues?limit=" + strconv.Itoa(limit)
		if query != "" {
			path += "&" + query
		}
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		got := gets[page%len(gets)](path)
		if got.status != http.StatusOK {
			t.Fatalf("page %d of %q = %d %.300s", page, query, got.status, got.body)
		}
		out.slowest = max(out.slowest, got.took)
		doc := got.json()
		items := idsOf(doc["items"])
		if len(items) > limit {
			t.Errorf("page %d of %q holds %d issues, over the limit %d", page, query, len(items), limit)
		}
		out.ids = append(out.ids, items...)
		out.pages++
		out.summaries = append(out.summaries, fmt.Sprint(doc["summary"]))
		next, _ := doc["next_cursor"].(string)
		if next == "" {
			return out
		}
		cursor = next
	}
}

// repeated lists the IDs that appear more than once.
func repeated(ids []string) []string {
	seen := map[string]int{}
	var out []string
	for _, id := range ids {
		seen[id]++
		if seen[id] == 2 {
			out = append(out, id)
		}
	}
	return out
}

// missing lists the IDs of want that got lacks.
func missing(want, got []string) []string {
	var out []string
	for _, id := range want {
		if !slices.Contains(got, id) {
			out = append(out, id)
		}
	}
	return out
}

func sameSet(left, right []string) bool {
	a, b := slices.Clone(left), slices.Clone(right)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// settle waits until each running replica has evaluated twice more, so the
// first of the two, with its alert pump, has finished on each.
func settle(t *testing.T, gate *issueGate, what string, running ...*replica) {
	t.Helper()
	want := map[string]int{}
	for _, r := range running {
		want[r.name] = gate.count(r.name) + 2
	}
	gate.waitCalls(t, what, want, nil)
}

// ---- the suites ----

// alertPair sets up two replicas with on-call on one database, not yet
// started, under AWS_REPLICAS_DIR/<dir>.
func alertPair(t *testing.T, dir, verdict string) (*issuesSetup, *replica, *replica, issueProcess, *pageReceiver) {
	t.Helper()
	dsn, bin, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_ISSUES_SERVER_BIN"), os.Getenv("AWS_REPLICAS_DIR")
	if dsn == "" || bin == "" || root == "" {
		t.Skip("needs TEST_POSTGRES_DSN, AWS_ISSUES_SERVER_BIN and AWS_REPLICAS_DIR")
	}
	pages := newPageReceiver(t)
	root = filepath.Join(root, dir)
	s := newIssuesSetup(t, root, dsn, verdict)
	a := newReplica(t, root, "replica-a", newFront(s.w))
	b := newReplica(t, root, "replica-b", newFront(s.w))
	t.Cleanup(func() { a.stop(); b.stop(); a.front.server.Close(); b.front.server.Close() })
	return s, a, b, issueProcess{bin: bin, dsn: dsn, gate: s.gate, lark: s.lark, pages: pages}, pages
}

// TestAWSIssueFirstReadAndOneCriticalOnTwoReplicas runs two replicas with
// on-call on one database against the bad-deploy estate: the first connect
// sends one first-read summary and pages nobody, and one new critical issue
// on a later evaluation sends one alert and one page.
func TestAWSIssueFirstReadAndOneCriticalOnTwoReplicas(t *testing.T) {
	s, a, b, process, pages := alertPair(t, "issue-alerts", "alerts-verdict.json")
	db, gate, lark := s.db, s.gate, s.lark

	ok := t.Run("first_connect_sends_one_summary_and_pages_nobody", func(t *testing.T) {
		a.t, b.t, db.t = t, t, t
		a.startIssues(process)
		b.startIssues(process)
		waitFor(t, "the first read to open the issue and send its summary", evaluationGuard, func() bool {
			return len(db.issueRows(issuerule.FiringRuleID)) == 1 && lark.count() >= 1
		})
		settle(t, gate, "two more evaluations on each replica after the first read", a, b)
		row := one(t, "after the first read", db.issueRows(issuerule.FiringRuleID))
		kinds := kindsOf(lark.messages())
		opened := db.eventDetails(row.id, "opened")
		alerted := db.eventDetails(row.id, "alerted")
		if lark.count() != 1 || len(kinds.summaries) != 1 || pages.count() != 0 {
			t.Errorf("first connect: %d Lark messages (%d summaries), %d pages; want 1 summary and 0 pages. messages: %.800q",
				lark.count(), len(kinds.summaries), pages.count(), lark.messages())
		}
		if len(kinds.summaries) == 1 && (firstReadCount(kinds.summaries[0]) != db.firstReadOpened() ||
			!strings.Contains(kinds.summaries[0], "checkout-5xx") || !strings.Contains(kinds.summaries[0], "Nobody was paged")) {
			t.Errorf("the summary does not say what the first read found: %.800s", kinds.summaries[0])
		}
		if row.state != "open" || len(opened) != 1 || opened[0] != "existed when first read" || len(alerted) != 1 {
			t.Errorf("issue %s/%s: opened %q, alerted %q; want open, one opening that existed when first read, one alerted event",
				row.id, row.state, opened, alerted)
		}
		s.out.put("first_connect", map[string]any{
			"issue": row.id, "opened": opened, "alerted": alerted, "lark_messages": lark.count(), "summaries": len(kinds.summaries),
			"pages": pages.count(), "summary": fmt.Sprintf("%.800s", strings.Join(kinds.summaries, "\n")),
			"evaluations": map[string]int{a.name: gate.count(a.name), b.name: gate.count(b.name)},
		})
	})
	if !ok {
		return
	}

	ok = t.Run("one_new_critical_sends_one_alert_and_one_page", func(t *testing.T) {
		a.t, b.t, db.t = t, t, t
		larkBefore, pagesBefore := lark.count(), pages.count()
		gate.setAnswer(issuerule.Answer{Surge: 1})
		waitFor(t, "the new critical issue to open and alert", evaluationGuard, func() bool {
			return len(db.issueRows(issuerule.SurgeRuleID)) == 1 && lark.count() > larkBefore
		})
		settle(t, gate, "two more evaluations on each replica after the new issue", a, b)
		row := one(t, "after the new issue", db.issueRows(issuerule.SurgeRuleID))
		fresh := lark.messages()[larkBefore:]
		kinds := kindsOf(fresh)
		alerted := db.eventDetails(row.id, "alerted")
		if len(fresh) != 1 || len(kinds.singles) != 1 || pages.count()-pagesBefore != 1 {
			t.Errorf("one new critical: %d new Lark messages (%d alone), %d new pages; want 1 and 1. messages: %.800q",
				len(fresh), len(kinds.singles), pages.count()-pagesBefore, fresh)
		}
		if len(kinds.singles) == 1 && !strings.Contains(kinds.singles[0], issuerule.SurgeAlarmPrefix+"1") {
			t.Errorf("the alert does not name the new issue: %.600s", kinds.singles[0])
		}
		if row.state != "open" || row.severity != "critical" || len(alerted) != 1 || db.events(row.id, "opened") != 1 {
			t.Errorf("issue %s %s/%s: alerted %q, %d opened events; want open/critical, one of each", row.id, row.state, row.severity, alerted, db.events(row.id, "opened"))
		}
		s.out.put("one_new_critical", map[string]any{
			"issue": row.id, "alerted": alerted, "new_lark_messages": len(fresh), "new_pages": pages.count() - pagesBefore,
			"message": fmt.Sprintf("%.600s", strings.Join(fresh, "\n")),
		})
	})
	s.out.put("totals", map[string]any{"ok": ok, "lark_messages": lark.count(), "pages": pages.count(), "page_records": pages.all()})
}

// TestAWSIssueSurgeAndCursorPagingOnTwoReplicas runs two replicas with
// on-call on one database: after the first read (the firing alarm and the
// listed medium alarms), seven new critical issues in one evaluation page
// five times and send the other two in one critical digest that pages
// once; then the Issues list, paged by cursor across both replicas while
// they write, never loses or repeats a row.
func TestAWSIssueSurgeAndCursorPagingOnTwoReplicas(t *testing.T) {
	s, a, b, process, pages := alertPair(t, "issue-surge", "surge-verdict.json")
	db, gate, lark := s.db, s.gate, s.lark
	a.t, b.t, db.t = t, t, t
	gate.setAnswer(issuerule.Answer{Listed: true})
	a.startIssues(process)
	b.startIssues(process)
	waitFor(t, "the first read's summary", evaluationGuard, func() bool {
		return len(db.issueRows(issuerule.FiringRuleID)) == 1 && len(db.issueRows(issuerule.ListedRuleID)) >= 2 && lark.count() >= 1
	})
	gate.waitCalls(t, "one more evaluation on each replica after the first read",
		map[string]int{a.name: gate.count(a.name) + 1, b.name: gate.count(b.name) + 1}, nil)
	if kinds := kindsOf(lark.messages()); lark.count() != 1 || len(kinds.summaries) != 1 || pages.count() != 0 {
		t.Fatalf("first read: %d Lark messages (%d summaries), %d pages; want 1 summary and 0 pages", lark.count(), len(kinds.summaries), pages.count())
	}
	s.out.put("first_read", map[string]any{"lark_messages": lark.count(), "pages": pages.count(), "listed": len(db.issueRows(issuerule.ListedRuleID))})

	ok := t.Run("seven_new_criticals_page_five_times_and_send_one_digest", func(t *testing.T) {
		a.t, b.t, db.t = t, t, t
		larkBefore, pagesBefore := lark.count(), pages.count()
		gate.setAnswer(issuerule.Answer{Surge: 7, Listed: true})
		waitFor(t, "the seven new critical issues to open and alert", evaluationGuard, func() bool {
			return len(db.issueRows(issuerule.SurgeRuleID)) == 7 && lark.count() >= larkBefore+6
		})
		settle(t, gate, "two more evaluations on each replica after the surge", a, b)
		fresh := lark.messages()[larkBefore:]
		kinds := kindsOf(fresh)
		newPages := pages.count() - pagesBefore
		details := map[string][]string{}
		alone, digested := 0, 0
		var openedAt []time.Time
		for _, row := range db.issueRows(issuerule.SurgeRuleID) {
			alerted := db.eventDetails(row.id, "alerted")
			details[row.id] = alerted
			openedAt = append(openedAt, db.eventAt(row.id, "opened"))
			if len(alerted) != 1 {
				t.Errorf("issue %s has %d alerted events, want 1: %q", row.id, len(alerted), alerted)
				continue
			}
			if strings.Contains(alerted[0], "digest of critical issues") {
				digested++
			} else {
				alone++
			}
		}
		slices.SortFunc(openedAt, func(x, y time.Time) int { return x.Compare(y) })
		oneEvaluation := len(openedAt) == 7 && openedAt[6].Sub(openedAt[0]) < 5*time.Second
		if !oneEvaluation {
			t.Errorf("the seven issues did not open in one evaluation: opened at %v", openedAt)
		}
		if len(fresh) != 6 || len(kinds.singles) != 5 || len(kinds.digests) != 1 || newPages != 6 || alone != 5 || digested != 2 {
			t.Errorf("seven new criticals: %d new Lark messages (%d alone, %d digests), %d new pages, %d alerted alone, %d in a digest; "+
				"want 6 messages (5 alone, 1 digest), 6 pages, 5 and 2. messages: %.1200q", len(fresh), len(kinds.singles), len(kinds.digests),
				newPages, alone, digested, fresh)
		}
		if len(kinds.digests) == 1 && !strings.Contains(kinds.digests[0], "2 critical issues opened") {
			t.Errorf("the digest does not hold the two issues over the cap: %.800s", kinds.digests[0])
		}
		if firing := one(t, "after the surge", db.issueRows(issuerule.FiringRuleID)); db.events(firing.id, "alerted") != 1 {
			t.Errorf("the issue open since the first read alerted again: %v", db.eventLog(firing.id))
		}
		s.out.put("seven_new_criticals", map[string]any{
			"new_lark_messages": len(fresh), "alone": len(kinds.singles), "digests": len(kinds.digests), "new_pages": newPages,
			"alerted": details, "opened_at": openedAt, "digest": fmt.Sprintf("%.800s", strings.Join(kinds.digests, "\n")),
		})
	})
	if !ok {
		return
	}

	t.Run("cursor_pages_lose_and_repeat_nothing_across_replicas_while_they_write", func(t *testing.T) {
		a.t, b.t, db.t = t, t, t
		// The listed alarms are open as medium issues, so the list holds
		// both tiers; every evaluation writes the firing issue again with a
		// new volatile note while the list is walked.
		// The real rules in the binary also read the world, and one of
		// their findings may still be confirming (a transient one opens on
		// a second read five minutes on): wait until a round of
		// evaluations on both replicas changes no open issue, so the walks
		// see a fixed set.
		settled := []string{}
		for round := 0; round < 6; round++ {
			before := db.activeIDs()
			settle(t, gate, "a round of evaluations before the walks", a, b)
			if sameSet(before, db.activeIDs()) {
				break
			}
			settled = append(settled, fmt.Sprintf("round %d: %d open, then %d", round, len(before), len(db.activeIDs())))
		}
		pagesBefore, larkBefore := pages.count(), lark.count()
		want := db.activeIDs()
		actNow := db.count(`SELECT count(*) FROM aws_issues WHERE state IN ('open', 'acknowledged', 'regressed') AND tier = 'act_now'`)
		firing := one(t, "before the walks", db.issueRows(issuerule.FiringRuleID))
		gets := []func(string) answer{
			func(path string) answer { return a.call(http.MethodGet, path, "") },
			func(path string) answer { return b.call(http.MethodGet, path, "") },
		}
		full := b.call(http.MethodGet, "/api/admin/aws/issues?limit=200", "")
		order := idsOf(full.json()["items"])
		type filtered struct {
			query string
			want  int
		}
		filters := []filtered{
			{"", len(want)},
			{"region=us-east-1", len(want)},
			// The firing issue, the seven surge criticals, and any high or
			// critical issue the real rules found in the world.
			{"tier=act_now", actNow},
			{"q=" + issuerule.SurgeAlarmPrefix, 7},
		}
		var walks []map[string]any
		var violations []string
		note := 0
		stop := map[string]int{a.name: gate.count(a.name) + 2, b.name: gate.count(b.name) + 2}
		walkAll := func() {
			for _, f := range filters {
				limits := []int{2}
				if f.query == "" {
					limits = []int{1, 2, 3}
				}
				for _, limit := range limits {
					got := walkList(t, gets, f.query, limit)
					dupes, lost := repeated(got.ids), []string(nil)
					if f.query == "" || strings.HasPrefix(f.query, "region=") {
						lost = missing(want, got.ids)
					}
					bad := len(dupes) > 0 || len(lost) > 0 || len(got.ids) != f.want
					if f.query == "" && !slices.Equal(got.ids, order) {
						bad = true
					}
					for _, summary := range got.summaries {
						if summary != got.summaries[0] {
							bad = true
						}
					}
					if bad {
						violations = append(violations, fmt.Sprintf("%s limit %d: %d issues (want %d), repeated %v, lost %v, pages %d, summaries %v",
							f.query, limit, len(got.ids), f.want, dupes, lost, got.pages, got.summaries))
					}
					walks = append(walks, map[string]any{"query": f.query, "limit": limit, "issues": len(got.ids), "pages": got.pages,
						"slowest_ms": got.slowest.Milliseconds(), "ok": !bad})
				}
			}
		}
		// Walk on every evaluation event until each replica has evaluated
		// twice more, each time with a new note so the evaluation writes.
		walkAll()
		gate.waitCalls(t, "two more evaluations on each replica while the list is walked", stop, func() {
			note++
			gate.setAnswer(issuerule.Answer{Surge: 7, Listed: true, Note: "walk-" + strconv.Itoa(note)})
			walkAll()
		})
		after := one(t, "after the walks", db.issueRows(issuerule.FiringRuleID))
		if !sameSet(want, db.activeIDs()) {
			t.Errorf("the set of open issues changed during the walks: before %v, after %v", want, db.activeIDs())
		}
		if !sameSet(want, order) {
			t.Errorf("the one-page list %v differs from the open rows %v", order, want)
		}
		if after.version <= firing.version {
			t.Errorf("no evaluation wrote during the walks: firing issue v%d before, v%d after", firing.version, after.version)
		}
		if len(violations) > 0 {
			t.Errorf("%d of %d walks lost, repeated or miscounted rows: %v", len(violations), len(walks), violations)
		}
		if pages.count() != pagesBefore || lark.count() != larkBefore {
			t.Errorf("the walks' evaluations sent %d messages and %d pages, want 0", lark.count()-larkBefore, pages.count()-pagesBefore)
		}
		s.out.put("cursor_walks", map[string]any{
			"open_issues": len(want), "act_now": actNow, "settle_rounds": settled, "walks": len(walks), "violations": violations,
			"firing_version": map[string]int64{"before": firing.version, "after": after.version},
			"walk_detail":    walks, "notes": note,
		})
	})
	s.out.put("totals", map[string]any{"lark_messages": lark.count(), "pages": pages.count(), "page_records": pages.all()})
}

// TestAWSIssueTransientConfirmsOnceAcrossAKill sights a transient critical
// finding on replica A alone, kills A before the confirming read, and
// starts replica B later: B confirms the pending mark A stored, five
// minutes or more after A's read, and opens, alerts and pages exactly once;
// A, started again, adds nothing.
func TestAWSIssueTransientConfirmsOnceAcrossAKill(t *testing.T) {
	dsn, bin, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_ISSUES_SERVER_BIN"), os.Getenv("AWS_REPLICAS_DIR")
	if dsn == "" || bin == "" || root == "" {
		t.Skip("needs TEST_POSTGRES_DSN, AWS_ISSUES_SERVER_BIN and AWS_REPLICAS_DIR")
	}
	pages := newPageReceiver(t)
	root = filepath.Join(root, "issue-transient")
	s := newIssuesSetup(t, root, dsn, "transient-verdict.json")
	db, gate, lark := s.db, s.gate, s.lark
	a := newReplica(t, root, "replica-a", newFront(s.w))
	b := newReplica(t, root, "replica-b", newFront(s.w))
	t.Cleanup(func() { a.stop(); b.stop(); a.front.server.Close(); b.front.server.Close() })
	process := issueProcess{bin: bin, dsn: dsn, gate: gate, lark: lark, pages: pages}

	// Both replicas take the first read, which baselines every rule.
	a.startIssues(process)
	b.startIssues(process)
	waitFor(t, "the first read's summary", evaluationGuard, func() bool {
		return len(db.issueRows(issuerule.FiringRuleID)) == 1 && lark.count() >= 1
	})
	// One more evaluation each: the first read, with every rule's
	// baseline, is written and summarized.
	gate.waitCalls(t, "one more evaluation on each replica after the first read",
		map[string]int{a.name: gate.count(a.name) + 1, b.name: gate.count(b.name) + 1}, nil)
	larkBefore, pagesBefore := lark.count(), pages.count()

	// A alone sights the transient finding.
	b.stop()
	gate.setAnswer(issuerule.Answer{Transient: true})
	waitFor(t, "replica A to store the pending mark", evaluationGuard, func() bool {
		return len(db.pendingRows(issuerule.TransientRuleID)) == 1
	})
	a.kill()
	killedAt := time.Now().UTC()
	marks := db.pendingRows(issuerule.TransientRuleID)
	mark := marks[0]
	early := db.issueRows(issuerule.TransientRuleID)
	// B starts well after the sighting: a mark of its own could confirm no
	// sooner than five minutes after B's start, minutes later than A's.
	const bDelay = 180 * time.Second
	time.Sleep(time.Until(mark.firstAt.Add(bDelay))) // testlint:allow B must start a fixed time after A's read to tell A's mark from one of its own
	// Taken before the launch: none of B's reads is older.
	bStarted := time.Now().UTC()
	b.startIssues(process)
	var samples []string
	var sampleErrors []string
	sample := func() {
		rows := db.pendingRows(issuerule.TransientRuleID)
		opened := db.issueRows(issuerule.TransientRuleID)
		samples = append(samples, fmt.Sprintf("%s pending=%d open=%d", time.Now().UTC().Format(time.TimeOnly), len(rows), len(opened)))
		if len(rows) > 1 || (len(rows) == 1 && !rows[0].firstAt.Equal(mark.firstAt)) {
			sampleErrors = append(sampleErrors, fmt.Sprintf("sample %d: pending rows %+v, want A's mark at %s or none", len(samples), rows, mark.firstAt))
		}
		if len(opened) > 1 {
			sampleErrors = append(sampleErrors, fmt.Sprintf("sample %d: %d issue rows", len(samples), len(opened)))
		}
	}
	confirmGuard := 9 * time.Minute
	deadline := time.Now().Add(confirmGuard)
	for len(db.issueRows(issuerule.TransientRuleID)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("replica B did not confirm the transient finding within %s of its start; pending %+v; samples %v", confirmGuard, db.pendingRows(issuerule.TransientRuleID), samples)
		}
		gate.waitCalls(t, "replica B's next evaluation", map[string]int{b.name: gate.count(b.name) + 1}, nil)
		sample()
	}
	waitFor(t, "B's alert and page for the confirmed issue", evaluationGuard, func() bool {
		return lark.count() > larkBefore && pages.count() > pagesBefore
	})
	row := one(t, "after B confirmed", db.issueRows(issuerule.TransientRuleID))
	openedAt := db.eventAt(row.id, "opened")
	larkAtConfirm, pagesAtConfirm := lark.count(), pages.count()

	// A comes back: nothing opens, alerts or pages again. Two evaluations
	// on A, so the first, with its pump, has finished.
	a.startIssues(process)
	gate.waitCalls(t, "two more evaluations on A, back", map[string]int{a.name: gate.count(a.name) + 2}, sample)
	end := one(t, "with A back", db.issueRows(issuerule.TransientRuleID))
	fresh := lark.messages()[larkBefore:]
	kinds := kindsOf(fresh)
	gap := openedAt.Sub(mark.firstAt)

	if len(early) != 0 || len(marks) != 1 || mark.firstRead || mark.org != "default" {
		t.Errorf("at A's sighting: issue rows %+v, marks %+v; want no issue and one default mark not made by a first read", early, marks)
	}
	if gap < 5*time.Minute {
		t.Errorf("the issue opened %s after A's read, before the 5-minute confirm wait", gap)
	}
	if !openedAt.Before(bStarted.Add(5 * time.Minute)) {
		t.Errorf("the issue opened at %s, 5 minutes or more after B started at %s: B confirmed on a mark of its own, not on A's (read at %s)",
			openedAt, bStarted, mark.firstAt)
	}
	if len(db.pendingRows(issuerule.TransientRuleID)) != 0 {
		t.Errorf("the pending mark is still stored after the confirmation: %+v", db.pendingRows(issuerule.TransientRuleID))
	}
	if end.state != "open" || db.events(row.id, "opened") != 1 || db.events(row.id, "alerted") != 1 {
		t.Errorf("issue %s/%s: events %v; want open, opened once, alerted once", end.id, end.state, db.eventLog(row.id))
	}
	if len(fresh) != 1 || len(kinds.singles) != 1 || pages.count()-pagesBefore != 1 || lark.count() != larkAtConfirm || pages.count() != pagesAtConfirm {
		t.Errorf("transient: %d new Lark messages (%d alone), %d new pages (%d at the confirm); want 1 message and 1 page. messages: %.800q",
			len(fresh), len(kinds.singles), pages.count()-pagesBefore, pagesAtConfirm-pagesBefore, fresh)
	}
	if len(sampleErrors) > 0 {
		t.Errorf("invariants broken while B confirmed: %v", sampleErrors)
	}
	s.out.put("transient", map[string]any{
		"mark":      map[string]any{"org": mark.org, "issue": mark.issue, "first_at": mark.firstAt, "first_read": mark.firstRead},
		"killed_at": killedAt, "b_started": bStarted, "opened_at": openedAt, "gap": gap.String(), "issue": row.id,
		"events": db.eventLog(row.id), "new_lark_messages": len(fresh), "new_pages": pages.count() - pagesBefore,
		"samples": samples, "sample_errors": sampleErrors,
		"evaluations": map[string]int{a.name: gate.count(a.name), b.name: gate.count(b.name)},
	})
}

// TestAWSIssueListAndPendingUnderEnterpriseLicence opens issues on the OSS
// server, then starts the licensed Enterprise server on the same database:
// its Issues list, paged by cursor, is the OSS list, and a transient
// finding it sights is stored as a pending mark under the licensed
// organization, confirmed from there, and opened, alerted and paged once.
func TestAWSIssueListAndPendingUnderEnterpriseLicence(t *testing.T) {
	dsn, bin, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_ISSUES_SERVER_BIN"), os.Getenv("AWS_REPLICAS_DIR")
	enterpriseBin, licence, org := os.Getenv("AWS_ISSUES_ENTERPRISE_BIN"), os.Getenv("AWS_ISSUES_LICENSE_KEY"), os.Getenv("AWS_ISSUES_LICENSE_ORG")
	if dsn == "" || bin == "" || root == "" || enterpriseBin == "" || licence == "" || org == "" {
		t.Skip("needs TEST_POSTGRES_DSN, AWS_ISSUES_SERVER_BIN, AWS_ISSUES_ENTERPRISE_BIN, AWS_ISSUES_LICENSE_KEY, AWS_ISSUES_LICENSE_ORG and AWS_REPLICAS_DIR")
	}
	pages := newPageReceiver(t)
	root = filepath.Join(root, "issue-enterprise")
	s := newIssuesSetup(t, root, dsn, "enterprise-verdict.json")
	db, gate, lark := s.db, s.gate, s.lark
	oss := newReplica(t, root, "oss", newFront(s.w))
	ent := newReplica(t, root, "enterprise", newFront(s.w))
	t.Cleanup(func() { oss.stop(); ent.stop(); oss.front.server.Close(); ent.front.server.Close() })

	// OSS: the first read finds the firing alarm and three surge alarms.
	gate.setAnswer(issuerule.Answer{Surge: 3})
	oss.startIssues(issueProcess{bin: bin, dsn: dsn, gate: gate, lark: lark, pages: pages})
	s.out.put("migration_oss", episodeSchema(t, db))
	waitFor(t, "the OSS first read", evaluationGuard, func() bool {
		return len(db.issueRows(issuerule.SurgeRuleID)) == 3 && lark.count() >= 1
	})
	// The summary went out, so the OSS pump has run; the time box leaves
	// no room for more OSS evaluations.
	ossGets := []func(string) answer{func(path string) answer { return oss.call(http.MethodGet, path, "") }}
	ossWalk := walkList(t, ossGets, "", 1)
	ossOrgs := db.count(`SELECT count(*) FROM aws_issues WHERE org_id <> 'default'`)
	ossCoverage := coverageOf(t, oss.call(http.MethodGet, "/api/admin/aws/coverage", ""))
	oss.stop()
	// What the default organization found before the licence, and how
	// often each was alerted: the licence must not alert any of them again.
	preLicence := db.texts(`SELECT DISTINCT id FROM aws_issues WHERE org_id = 'default' AND state IN ('open', 'acknowledged', 'regressed') ORDER BY id`)
	preAlerted := map[string]int{}
	for _, id := range preLicence {
		preAlerted[id] = db.events(id, "alerted")
	}

	// Enterprise, licensed, on the same database. Its first evaluations
	// also sight a transient finding, which waits for its confirming read
	// five minutes later; meanwhile the list is compared.
	larkBefore, pagesBefore := lark.count(), pages.count()
	gate.setAnswer(issuerule.Answer{Surge: 3, Transient: true})
	from := ent.logSize()
	ent.startIssues(issueProcess{bin: enterpriseBin, dsn: dsn, gate: gate, lark: lark, pages: pages, licence: licence, enterprise: true})
	var password string
	waitFor(t, "the licensed server's one-time admin credentials", 60*time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(ent.dir, "server.log"))
		if err != nil || int64(len(data)) < from {
			return false
		}
		if match := bootstrapPassword.FindSubmatch(data[from:]); match != nil {
			password = string(match[1])
			return true
		}
		return false
	})
	login := ent.callWith(http.MethodPost, "/enterprise/api/auth/local/login", `{"username":"admin","password":"`+password+`"}`, nil)
	cookie := ""
	for _, line := range login.header.Values("Set-Cookie") {
		if name, _, found := strings.Cut(line, ";"); found && cookie == "" {
			cookie = name
		}
	}
	if login.status != http.StatusOK || cookie == "" {
		t.Fatalf("licensed admin login = %d %.300s", login.status, login.body)
	}
	session := map[string]string{"Cookie": cookie}
	entGets := []func(string) answer{func(path string) answer { return ent.callWith(http.MethodGet, path, "", session) }}
	// The coverage the licensed server shows while its collector has
	// registered the account's units but not read them yet: what the OSS
	// server read before the licence answers for them, never "not
	// checked". Sampled from the login for 30 samples.
	var coverageSamples []string
	var coverageBroken []string
	sampleUntil(t, 2*time.Minute, func() bool {
		got := coverageOf(t, ent.callWith(http.MethodGet, "/api/admin/aws/coverage", "", session))
		line := time.Now().UTC().Format("15:04:05.000") + " " + got.String()
		coverageSamples = append(coverageSamples, line)
		if got.status != http.StatusOK || got.accountsRead != ossCoverage.accountsRead || got.notChecked > ossCoverage.notChecked || got.accounts != ossCoverage.accounts {
			coverageBroken = append(coverageBroken, line)
		}
		return len(coverageSamples) >= 30
	})
	if ossCoverage.status != http.StatusOK || len(coverageBroken) > 0 {
		t.Errorf("licensed coverage after the upgrade differs from the OSS coverage %s in %d of %d samples: %v",
			ossCoverage.String(), len(coverageBroken), len(coverageSamples), coverageBroken)
	}
	s.out.put("coverage_after_licence", map[string]any{"oss": ossCoverage.String(), "samples": coverageSamples, "broken": coverageBroken})
	gate.waitCalls(t, "an Enterprise evaluation", map[string]int{ent.name: gate.count(ent.name) + 1}, nil)
	s.out.put("migration_enterprise", episodeSchema(t, db))
	entWalk := walkList(t, entGets, "", 1)
	entWalk2 := walkList(t, entGets, "", 2)
	// The firing alarm, the three surge alarms, and what the real rules in
	// the binary found in the world: every open issue, in both lists.
	// An issue the Enterprise server writes is kept under its organization
	// beside the default row it read: the list shows each ID once.
	active := slices.Compact(slices.Sorted(slices.Values(db.activeIDs())))
	if !slices.Equal(entWalk.ids, ossWalk.ids) || !slices.Equal(entWalk2.ids, ossWalk.ids) || !sameSet(ossWalk.ids, active) || len(ossWalk.ids) < 4 {
		t.Errorf("Enterprise list %v (limit 2: %v) differs from the OSS list %v (want the same %d open issues in the same order)",
			entWalk.ids, entWalk2.ids, ossWalk.ids, len(active))
	}
	s.out.put("open_rows_at_compare", db.texts(`SELECT org_id || ' ' || id || ' ' || rule || ' ' || severity || ' ' || state || ' ' || to_char(opened_at, 'HH24:MI:SS') || ' ' || title
		FROM aws_issues WHERE state IN ('open', 'acknowledged', 'regressed') ORDER BY org_id, opened_at`))
	s.out.put("lists_at_compare", map[string]any{"oss": ossWalk.ids, "enterprise": entWalk.ids})
	if entWalk.summaries[0] != ossWalk.summaries[0] {
		t.Errorf("Enterprise summary %s differs from the OSS summary %s", entWalk.summaries[0], ossWalk.summaries[0])
	}

	// The transient finding the Enterprise server sighted.
	waitFor(t, "the Enterprise server to store the pending mark", evaluationGuard, func() bool {
		return len(db.pendingRows(issuerule.TransientRuleID)) == 1
	})
	marks := db.pendingRows(issuerule.TransientRuleID)
	hidden := walkList(t, entGets, "", 50)
	confirmGuard := 9 * time.Minute
	deadline := time.Now().Add(confirmGuard)
	var pendingSeen []string
	for len(db.issueRows(issuerule.TransientRuleID)) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the Enterprise server did not confirm the transient finding within %s; pending %+v", confirmGuard, db.pendingRows(issuerule.TransientRuleID))
		}
		gate.waitCalls(t, "the next Enterprise evaluation", map[string]int{ent.name: gate.count(ent.name) + 1}, nil)
		for _, row := range db.pendingRows(issuerule.TransientRuleID) {
			pendingSeen = append(pendingSeen, row.org+" "+row.firstAt.Format(time.TimeOnly))
		}
	}
	if !sampleUntil(t, evaluationGuard, func() bool { return lark.count() > larkBefore && pages.count() > pagesBefore }) {
		confirmed := one(t, "the confirmed transient issue", db.issueRows(issuerule.TransientRuleID))
		s.out.put("confirmed_not_alerted", map[string]any{"issue": confirmed.id, "state": confirmed.state, "severity": confirmed.severity,
			"events": db.eventLog(confirmed.id), "payload": confirmed.payload, "pending": fmt.Sprint(marks),
			"new_lark": lark.messages()[larkBefore:], "new_pages": pages.count() - pagesBefore})
		t.Fatalf("the confirmed transient issue was not alerted and paged within %s: %d new messages, %d new pages; events %v",
			evaluationGuard, lark.count()-larkBefore, pages.count()-pagesBefore, db.eventLog(confirmed.id))
	}
	gate.waitCalls(t, "one more Enterprise evaluation after the confirmation", map[string]int{ent.name: gate.count(ent.name) + 1}, nil)
	row := one(t, "after the confirmation", db.issueRows(issuerule.TransientRuleID))
	afterWalk := walkList(t, entGets, "", 2)
	fresh := lark.messages()[larkBefore:]
	gap := db.eventAt(row.id, "opened").Sub(marks[0].firstAt)

	if ossOrgs != 0 {
		t.Errorf("the OSS server wrote %d issue rows outside the default organization", ossOrgs)
	}
	if len(marks) != 1 || marks[0].org != org {
		t.Errorf("the Enterprise pending mark is %+v, want one under %s", marks, org)
	}
	for _, seen := range pendingSeen {
		if !strings.HasPrefix(seen, org+" ") || seen != pendingSeen[0] {
			t.Errorf("pending marks seen while waiting: %v, want only the first one under %s", pendingSeen, org)
			break
		}
	}
	if slices.Contains(hidden.ids, row.id) || !sameSet(hidden.ids, entWalk.ids) || hidden.summaries[0] != entWalk.summaries[0] {
		t.Errorf("the pending mark showed or counted: list %v, summary %s (was %s)", hidden.ids, hidden.summaries[0], entWalk.summaries[0])
	}
	if row.org != org || gap < 5*time.Minute || db.events(row.id, "opened") != 1 || db.events(row.id, "alerted") != 1 {
		t.Errorf("confirmed issue %s under %s, %s after the sighting; events %v; want under %s, 5 minutes or more, opened and alerted once",
			row.id, row.org, gap, db.eventLog(row.id), org)
	}
	if len(db.pendingRows(issuerule.TransientRuleID)) != 0 {
		t.Errorf("the pending mark is still stored: %+v", db.pendingRows(issuerule.TransientRuleID))
	}
	if len(fresh) != 1 || pages.count()-pagesBefore != 1 {
		t.Errorf("Enterprise confirm: %d new Lark messages, %d new pages; want 1 and 1. messages: %.800q", len(fresh), pages.count()-pagesBefore, fresh)
	}
	// The list after the confirmation: the issues listed before it and the
	// confirmed one, each once. The real rules may open more meanwhile; each
	// is recorded with its events (none may be a duplicate of a listed one).
	var extra []string
	for _, id := range afterWalk.ids {
		if id != row.id && !slices.Contains(entWalk.ids, id) {
			extra = append(extra, id)
		}
	}
	missing := slices.DeleteFunc(slices.Clone(entWalk.ids), func(id string) bool { return slices.Contains(afterWalk.ids, id) })
	if !slices.Contains(afterWalk.ids, row.id) || len(repeated(afterWalk.ids)) > 0 || len(missing) > 0 {
		t.Errorf("Enterprise list after the confirmation: %v, want the %d listed issues and the confirmed one, each once (missing %v)", afterWalk.ids, len(entWalk.ids), missing)
	}
	extraRows := map[string]any{}
	for _, id := range extra {
		extraRows[id] = map[string]any{"rows": db.texts(`SELECT org_id || ' ' || rule || ' ' || severity || ' ' || state || ' ' || title FROM aws_issues WHERE id = $1 ORDER BY org_id`, id),
			"events": db.eventLog(id)}
	}
	s.out.put("opened_after_compare", extraRows)
	// Issues found before the licence are not new to the licensed server:
	// no alerted event under any organization, so no message or page.
	realerted := map[string][]string{}
	for _, id := range preLicence {
		if id == row.id {
			continue
		}
		if n := db.events(id, "alerted"); n != preAlerted[id] {
			realerted[id] = db.eventLog(id)
		}
	}
	if len(preLicence) < 4 || len(realerted) > 0 {
		t.Errorf("issues found before the licence (%d) alerted again under the licence: %v", len(preLicence), realerted)
	}
	// Nothing is left waiting in a held first-read summary.
	held := db.texts(`SELECT org_id || ' ' || id || ' ' || rule FROM aws_issues
		WHERE payload->'alerted'->'pending' @> '[{"group":"first-read"}]' ORDER BY org_id, id`)
	if len(held) > 0 {
		t.Errorf("alerts left held in a first-read summary after the licence: %v", held)
	}
	s.out.put("pre_licence", map[string]any{"episodes": db.episodeRows(), "ids": preLicence, "alerted_before": preAlerted, "realerted": realerted, "held_first_read": held,
		"pending_any": db.texts(`SELECT org_id || ' ' || id || ' ' || (payload->'alerted'->'pending')::text FROM aws_issues
			WHERE jsonb_array_length(coalesce(payload->'alerted'->'pending', '[]'::jsonb)) > 0 ORDER BY org_id, id`)})
	s.out.put("enterprise", map[string]any{
		"org": org, "oss_walk": ossWalk.ids, "enterprise_walk": entWalk.ids, "enterprise_walk_limit2": entWalk2.ids,
		"summary_oss": ossWalk.summaries[0], "summary_enterprise": entWalk.summaries[0], "oss_rows_outside_default": ossOrgs,
		"mark": fmt.Sprintf("%+v", marks), "pending_seen": pendingSeen, "hidden_walk": hidden.ids, "issue": row.id, "issue_org": row.org,
		"gap": gap.String(), "events": db.eventLog(row.id), "new_lark_messages": len(fresh), "new_pages": pages.count() - pagesBefore,
		"after_walk": afterWalk.ids, "login_status": login.status,
	})
}

// coverage is the part of /api/admin/aws/coverage a licence must not
// change: accounts read, "not checked" rows and each account's read state.
type coverage struct {
	status, accountsRead, notChecked int
	accounts                         string
}

func (c coverage) String() string {
	return fmt.Sprintf("status %d, accounts read %d, not-checked rows %d, accounts [%s]", c.status, c.accountsRead, c.notChecked, c.accounts)
}

func coverageOf(t *testing.T, got answer) coverage {
	t.Helper()
	out := coverage{status: got.status}
	var body struct {
		Summary struct {
			AccountsRead int `json:"accounts_read"`
		} `json:"summary"`
		NotRead []struct {
			Reason string `json:"reason"`
		} `json:"not_read"`
		Accounts []struct {
			Account, Read, Reason string
		} `json:"accounts"`
	}
	if got.status != http.StatusOK || json.Unmarshal(got.body, &body) != nil {
		out.accounts = fmt.Sprintf("%.200s", got.body)
		return out
	}
	out.accountsRead = body.Summary.AccountsRead
	var accounts []string
	for _, row := range body.NotRead {
		if row.Reason == "not_checked" {
			out.notChecked++
		}
	}
	for _, account := range body.Accounts {
		accounts = append(accounts, account.Account+" "+account.Read+" "+account.Reason)
	}
	out.accounts = strings.Join(accounts, "; ")
	return out
}

// episodeSchema checks the first-read episode migration on the test's
// fresh database: recorded once in the ledger, its table and the
// baseline column in place.
func episodeSchema(t *testing.T, db *database) map[string]any {
	t.Helper()
	ledger := db.count(`SELECT count(*) FROM versus_schema_migrations WHERE filename = '058_aws_issue_episodes.sql'`)
	table := db.count(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'aws_issue_episodes'`)
	columns := db.texts(`SELECT column_name || ' ' || data_type || ' ' || is_nullable FROM information_schema.columns
		WHERE table_schema = current_schema() AND (table_name = 'aws_issue_episodes' OR (table_name = 'aws_issue_baselines' AND column_name = 'episode_started_at'))
		ORDER BY table_name, ordinal_position`)
	key := db.texts(`SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
		WHERE i.indrelid = 'aws_issue_episodes'::regclass AND i.indisprimary ORDER BY a.attname`)
	if ledger != 1 || table != 1 || len(columns) != 6 || !slices.Equal(key, []string{"account_id", "org_id", "started_at"}) {
		t.Errorf("the episode migration: ledger rows %d, table %d, columns %v, primary key %v; want 1, 1, the 5 episode columns and the baseline column, (org_id, account_id, started_at)",
			ledger, table, columns, key)
	}
	return map[string]any{"ledger_rows": ledger, "table": table, "columns": columns, "primary_key": key}
}

// heldFirstRead lists the issues with an alert waiting in a first-read
// summary.
func (d *database) heldFirstRead() []string {
	return d.texts(`SELECT org_id || ' ' || id || ' ' || rule || ' ' || account_id FROM aws_issues WHERE payload->'alerted'->'pending' @> '[{"group":"first-read"}]' ORDER BY 1`)
}

// unitStates lists the collection units of the accounts with their state.
func (d *database) unitStates(accounts []string) []string {
	var out []string
	for _, account := range accounts {
		out = append(out, d.texts(`SELECT account || ' ' || region || ' ' || service || ' ' || state || ' ' || error_code || ' attempted ' || coalesce(to_char(attempted_at, 'HH24:MI:SS'), '-') || ' good ' || coalesce(to_char(last_good_at, 'HH24:MI:SS'), '-')
			FROM aws_sync_units WHERE account = $1 ORDER BY 1`, account)...)
	}
	return out
}

// unsentEpisodes counts the first-read episodes no read organization has
// sent yet.
func (d *database) unsentEpisodes() int {
	return d.count(`SELECT count(*) FROM (SELECT account_id, started_at FROM aws_issue_episodes GROUP BY account_id, started_at HAVING count(summary_sent_at) = 0) open`)
}

// episodeRows lists the stored first-read episodes.
func (d *database) episodeRows() []string {
	return d.texts(`SELECT org_id || ' ' || account_id || ' ' || kind || ' ' || to_char(started_at, 'HH24:MI:SS.MS') || ' sent ' || coalesce(to_char(summary_sent_at, 'HH24:MI:SS.MS'), '-')
		FROM aws_issue_episodes ORDER BY started_at, org_id`)
}

// TestAWSIssueLicenceDuringFirstRead holds the account's bucket reads, so
// the OSS server's first read is still going when the firing alarm and
// three surge alarms open: they wait for the first-read summary and
// nothing is sent. The licensed Enterprise server then takes over the
// database in the middle of that first read. When the bucket reads finish,
// the first read goes out as one summary that pages nobody, every alarm
// in it once, and nothing stays held.
func TestAWSIssueLicenceDuringFirstRead(t *testing.T) {
	dsn, bin, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_ISSUES_SERVER_BIN"), os.Getenv("AWS_REPLICAS_DIR")
	enterpriseBin, licence, org := os.Getenv("AWS_ISSUES_ENTERPRISE_BIN"), os.Getenv("AWS_ISSUES_LICENSE_KEY"), os.Getenv("AWS_ISSUES_LICENSE_ORG")
	if dsn == "" || bin == "" || root == "" || enterpriseBin == "" || licence == "" || org == "" {
		t.Skip("needs TEST_POSTGRES_DSN, AWS_ISSUES_SERVER_BIN, AWS_ISSUES_ENTERPRISE_BIN, AWS_ISSUES_LICENSE_KEY, AWS_ISSUES_LICENSE_ORG and AWS_REPLICAS_DIR")
	}
	pages := newPageReceiver(t)
	root = filepath.Join(root, "issue-licence-first-read")
	s := newIssuesSetup(t, root, dsn, "licence-first-read-verdict.json")
	db, gate, lark := s.db, s.gate, s.lark
	s.w.holdService("s3")
	t.Cleanup(func() { s.w.releaseService("s3") })
	oss := newReplica(t, root, "oss", newFront(s.w))
	ent := newReplica(t, root, "enterprise", newFront(s.w))
	t.Cleanup(func() { oss.stop(); ent.stop(); oss.front.server.Close(); ent.front.server.Close() })
	alarmIDs := func() []string {
		var out []string
		for _, rule := range []string{issuerule.FiringRuleID, issuerule.SurgeRuleID} {
			for _, row := range db.issueRows(rule) {
				out = append(out, row.id)
			}
		}
		return slices.Compact(slices.Sorted(slices.Values(out)))
	}

	// OSS: the alarms open while the bucket reads are still in flight.
	gate.setAnswer(issuerule.Answer{Surge: 3})
	oss.startIssues(issueProcess{bin: bin, dsn: dsn, gate: gate, lark: lark, pages: pages})
	s.out.put("migration", episodeSchema(t, db))
	waitFor(t, "the OSS first read to open the firing and surge alarms", evaluationGuard, func() bool {
		return len(alarmIDs()) == 4
	})
	gate.waitCalls(t, "one more OSS evaluation with the bucket reads held", map[string]int{oss.name: gate.count(oss.name) + 1}, nil)
	ossLark, ossPages := lark.count(), pages.count()
	ossEpisodes := db.episodeRows()
	ossBucketsRead := db.count(`SELECT count(*) FROM aws_sync_units WHERE account = $1 AND service = 's3' AND last_good_at IS NOT NULL`, issuesAccount)
	oss.stop()
	if ossLark != 0 || ossPages != 0 || ossBucketsRead != 0 {
		t.Fatalf("the OSS first read was not still going at the licence: %d messages, %d pages, %d bucket units read; episodes %v",
			ossLark, ossPages, ossBucketsRead, ossEpisodes)
	}

	// Enterprise, licensed, mid first read: still nothing sent. With
	// AWS_ISSUES_FIRST_READ_RESTART_ONLY set the OSS binary starts again
	// instead, unlicensed: the same restart mid first read without the
	// licence, to tell the two apart.
	if os.Getenv("AWS_ISSUES_FIRST_READ_RESTART_ONLY") != "" {
		org = "default"
		ent.startIssues(issueProcess{bin: bin, dsn: dsn, gate: gate, lark: lark, pages: pages})
	} else {
		ent.startIssues(issueProcess{bin: enterpriseBin, dsn: dsn, gate: gate, lark: lark, pages: pages, licence: licence, enterprise: true})
	}
	gate.waitCalls(t, "an Enterprise evaluation with the bucket reads held", map[string]int{ent.name: gate.count(ent.name) + 1}, nil)
	midLark, midPages := lark.count(), pages.count()
	midEpisodes := db.episodeRows()
	s.w.releaseService("s3")
	released := time.Now().UTC()
	sent := sampleUntil(t, evaluationGuard, func() bool { return lark.count() > 0 })
	gate.waitCalls(t, "a second Enterprise evaluation after the summary", map[string]int{ent.name: gate.count(ent.name) + 2}, nil)

	messages := lark.messages()
	kinds := kindsOf(messages)
	inSummary := db.texts(`SELECT DISTINCT issue_id FROM aws_issue_events WHERE kind = 'alerted' AND detail LIKE 'alert recorded: in a first-read summary%' ORDER BY 1`)
	otherAlerts := db.texts(`SELECT org_id || ' ' || issue_id || ' ' || detail FROM aws_issue_events WHERE kind = 'alerted' AND detail NOT LIKE 'alert recorded: in a first-read summary%' ORDER BY 1`)
	// Held is judged on the copy the running server answers with: its own
	// organization's row, or the default row it has not written over. A
	// licensed server leaves the default copy as the OSS server wrote it.
	held := db.texts(`SELECT org_id || ' ' || id || ' ' || rule FROM aws_issues i
		WHERE jsonb_array_length(coalesce(payload->'alerted'->'pending', '[]'::jsonb)) > 0
		AND (org_id = $1 OR NOT EXISTS (SELECT 1 FROM aws_issues w WHERE w.id = i.id AND w.org_id = $1)) ORDER BY 1`, org)
	staleDefault := db.texts(`SELECT org_id || ' ' || id || ' ' || rule FROM aws_issues WHERE org_id <> $1
		AND jsonb_array_length(coalesce(payload->'alerted'->'pending', '[]'::jsonb)) > 0 ORDER BY 1`, org)
	unsent := db.count(`SELECT count(*) FROM (SELECT account_id, started_at FROM aws_issue_episodes GROUP BY account_id, started_at HAVING count(summary_sent_at) = 0) open`)
	initial := db.count(`SELECT count(DISTINCT started_at) FROM aws_issue_episodes WHERE account_id = $1 AND kind = 'initial'`, issuesAccount)
	alarms := alarmIDs()
	alarmAlerts := map[string]int{}
	for _, id := range alarms {
		alarmAlerts[id] = db.events(id, "alerted")
	}

	if midLark != 0 || midPages != 0 {
		t.Errorf("the licensed server sent %d messages and %d pages mid first read, want none until the read finishes", midLark, midPages)
	}
	if !sent || len(kinds.summaries) != 1 || len(kinds.singles) != 0 || len(kinds.digests) != 0 || pages.count() != 0 {
		t.Errorf("a licence during the first read: %d summaries, %d alerts, %d digests, %d pages; want 1 summary and nothing else. messages: %.900q",
			len(kinds.summaries), len(kinds.singles), len(kinds.digests), pages.count(), messages)
	}
	if len(kinds.summaries) == 1 && firstReadCount(kinds.summaries[0]) != len(inSummary) {
		t.Errorf("the summary names %d issues, the database put %d in it", firstReadCount(kinds.summaries[0]), len(inSummary))
	}
	for id, n := range alarmAlerts {
		if n != 1 || !slices.Contains(inSummary, id) {
			t.Errorf("alarm issue %s: %d alerted events, in the summary %v; want once, in the summary. events %v", id, n, slices.Contains(inSummary, id), db.eventLog(id))
		}
	}
	if len(otherAlerts) > 0 || len(held) > 0 || unsent > 0 || initial != 1 {
		t.Errorf("after the summary: alerts outside it %v, alerts still pending %v, %d episodes unsent, %d initial episodes (want none, none, 0, 1); episodes %v",
			otherAlerts, held, unsent, initial, db.episodeRows())
	}
	s.out.put("licence_first_read", map[string]any{
		"org": org, "alarms": alarms, "alarm_alerted": alarmAlerts, "oss_messages": ossLark, "oss_pages": ossPages, "oss_bucket_units_read": ossBucketsRead,
		"oss_episodes": ossEpisodes, "mid_messages": midLark, "mid_pages": midPages, "mid_episodes": midEpisodes, "released": released,
		"summaries": kinds.summaries, "singles": kinds.singles, "digests": kinds.digests, "pages": pages.count(), "in_summary": inSummary,
		"other_alerts": otherAlerts, "held": held, "pending_in_unwritten_default_rows": staleDefault, "unsent_episodes": unsent, "initial_episodes": initial, "episodes": db.episodeRows(),
		"open_rows":     db.texts(`SELECT org_id || ' ' || id || ' ' || rule || ' ' || severity || ' ' || state FROM aws_issues ORDER BY org_id, rule, id`),
		"message_times": lark.arrivals(),
		"units": db.texts(`SELECT region || ' ' || service || ' ' || state || ' ' || error_code || ' attempted ' || coalesce(to_char(attempted_at, 'HH24:MI:SS'), '-') || ' good ' || coalesce(to_char(last_good_at, 'HH24:MI:SS'), '-')
			FROM aws_sync_units WHERE account = $1 ORDER BY 1`, issuesAccount),
	})
}
