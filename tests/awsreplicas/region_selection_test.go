package awsreplicas

// The Region selection test runs an estate account that reads one Region
// while its public bucket lives in another, on the same real server
// binary, Postgres database and in-code fake AWS as the reliability tests
// (reliability_test.go). The variables reliability_test.go lists are
// needed; it skips without them.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// otherRegion is where the public bucket lives: not a Region the account
// reads.
const otherRegion = "us-east-1"

var (
	bucketEntry = regexp.MustCompile(`(<Bucket><Name>` + regexp.QuoteMeta(fakeaws.EstatePublicBucket) + `</Name>.*?<BucketRegion>)[^<]*(</BucketRegion>)`)
	publicGrant = regexp.MustCompile(`<Grant><Grantee[^>]*>(?:(?:<URI>[^<]*</URI>)|[^<])*?<URI>http://acs\.amazonaws\.com/groups/global/AllUsers</URI></Grantee><Permission>[^<]*</Permission></Grant>`)
)

func (f *estateFront) setBucket(region string, private bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bucketRegion, f.bucketPrivate = region, private
}

// serveBucket answers ListBuckets with the public bucket in region, and
// the public bucket's ACL without its public grant while private is set.
func (f *estateFront) serveBucket(writer http.ResponseWriter, request *http.Request, action, region string, private bool) {
	recorder := httptest.NewRecorder()
	f.fake.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if recorder.Code == http.StatusOK {
		switch {
		case action == "s3:ListAllMyBuckets" && region != "":
			body = bucketEntry.ReplaceAllString(body, "${1}"+region+"${2}")
		case action == "s3:GetBucketAcl" && private && strings.Trim(request.URL.Path, "/") == fakeaws.EstatePublicBucket:
			body = publicGrant.ReplaceAllString(body, "")
		}
	}
	relay(writer, recorder, []byte(body))
}

// TestAWSRegionSelectionBucketElsewhere connects the data account reading
// only its home Region, with its bucket dat-tmp-8a9b0c in another Region
// and not yet public. After the first read the bucket becomes public: the
// public bucket issue opens in the bucket's Region, is alerted once and
// pages once, and stays open over later evaluations and a restart (the
// account-wide baseline of a rule with a global input; the bucket's Region
// is never "no longer read"). A 2-minute inventory cadence (a documented
// setting) re-reads the bucket within the time box; a 30-second health
// cadence keeps evaluations about a minute apart.
func TestAWSRegionSelectionBucketElsewhere(t *testing.T) {
	run := newIdentityRun(t, "region-selection")
	s := run.s
	s.health, s.inventory = "30s", "2m"
	run.accounts = []string{fakeaws.EstateData}
	run.front.setBucket(otherRegion, true)
	bucketIssues := func() []listedIssue { return itemsOfRules(run.api.issues(t).Items, "public-bucket") }

	started := time.Now().UTC()
	run.start()
	run.connect()
	run.unitsSince(started, "the bucket read of the data account", "s3")
	if !sampleUntil(t, reliabilityGuard, func() bool { return len(kindsOf(s.lark.messages()).summaries) == 1 }) {
		t.Fatalf("no first-read summary within %s", reliabilityGuard)
	}
	run.evaluations(1, "one evaluation after the first read")
	if got := bucketIssues(); len(got) != 0 {
		run.fail("before the bucket is public, public bucket issues: %v", itemStrings(got))
	}
	baseLark, basePages := len(s.lark.messages()), s.pages.count()
	s.out.put("private", map[string]any{"summaries": len(kindsOf(s.lark.messages()).summaries), "pages": basePages})

	// The bucket becomes public.
	public := time.Now().UTC()
	run.front.setBucket(otherRegion, false)
	var opened []listedIssue
	if !sampleUntil(t, confirmGuard, func() bool {
		opened = bucketIssues()
		return len(opened) == 1 && s.pages.count() > basePages
	}) {
		run.fail("the public bucket issue and its page did not come within %s: issues %v, pages %d", confirmGuard, itemStrings(opened), s.pages.count()-basePages)
	}
	openedAfter := time.Since(public).Round(time.Second).String()
	if len(opened) != 1 {
		t.Fatalf("public bucket issues: %v", itemStrings(opened))
	}
	issue := opened[0]

	// It stays open: three evaluations, then a restart and two more.
	var samples []string
	sample := func(when string) {
		got := bucketIssues()
		state := "missing"
		if len(got) == 1 {
			state = got[0].State + "/" + got[0].Confirm
		}
		samples = append(samples, fmt.Sprintf("%s %s pages=%d", when, state, s.pages.count()-basePages))
		if len(got) != 1 || got[0].ID != issue.ID || got[0].State != "open" {
			run.fail("%s: the public bucket issue is %v, want %s open", when, itemStrings(got), issue.ID)
		}
	}
	for index := 1; index <= 3; index++ {
		run.evaluations(1, "an evaluation with the bucket public")
		sample(fmt.Sprintf("evaluation %d", index))
	}
	run.restart()
	for index := 1; index <= 2; index++ {
		run.evaluations(1, "an evaluation after the restart")
		sample(fmt.Sprintf("after restart, evaluation %d", index))
	}
	fresh := s.lark.messages()[baseLark:]
	kinds := kindsOf(fresh)
	resolved := run.resolvedEvents(started)
	alertsNaming := 0
	for _, message := range kinds.singles {
		if strings.Contains(message, fakeaws.EstatePublicBucket) {
			alertsNaming++
		}
	}
	if issue.Region != otherRegion || issue.Severity != "high" {
		run.fail("the public bucket issue: region %q, severity %s; want %s, high", issue.Region, issue.Severity, otherRegion)
	}
	if pages := s.pages.count() - basePages; pages != 1 {
		run.fail("the public bucket paged %d times, want 1", pages)
	}
	if len(kinds.singles) != 1 || alertsNaming != 1 || len(kinds.summaries) != 0 || len(kinds.digests) != 0 {
		run.fail("after the bucket became public: %d alerts (%d naming the bucket), %d summaries, %d digests; want 1, 1, 0, 0: %.600q",
			len(kinds.singles), alertsNaming, len(kinds.summaries), len(kinds.digests), fresh)
	}
	if len(resolved) > 0 {
		run.fail("issues resolved or regressed: %v", resolved)
	}
	s.out.put("public", map[string]any{"issue": issue.String(), "region": issue.Region, "owner": issue.Owner, "opened_after": openedAfter,
		"samples": samples, "pages": s.pages.count() - basePages, "messages": fresh, "resolved": resolved,
		"events": s.db.eventLog(issue.ID), "failures": run.failures})
}

// The front's rewrites move only the public bucket and drop only its
// public grant.
func TestRegionSelectionRewrites(t *testing.T) {
	list := `<Buckets><Bucket><Name>dat-tmp-8a9b0c</Name><CreationDate>2025-01-01T00:00:00.000Z</CreationDate><BucketRegion>eu-south-2</BucketRegion></Bucket><Bucket><Name>x</Name><BucketRegion>eu-south-2</BucketRegion></Bucket></Buckets>`
	got := bucketEntry.ReplaceAllString(list, "${1}us-east-1${2}")
	if got != `<Buckets><Bucket><Name>dat-tmp-8a9b0c</Name><CreationDate>2025-01-01T00:00:00.000Z</CreationDate><BucketRegion>us-east-1</BucketRegion></Bucket><Bucket><Name>x</Name><BucketRegion>eu-south-2</BucketRegion></Bucket></Buckets>` {
		t.Fatal(got)
	}
	acl := `<Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="CanonicalUser"><ID>abc</ID></Grantee><Permission>FULL_CONTROL</Permission></Grant><Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group"><URI>http://acs.amazonaws.com/groups/global/AllUsers</URI></Grantee><Permission>READ</Permission></Grant></AccessControlList>`
	if got := publicGrant.ReplaceAllString(acl, ""); got != `<Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="CanonicalUser"><ID>abc</ID></Grantee><Permission>FULL_CONTROL</Permission></Grant></AccessControlList>` {
		t.Fatal(got)
	}
}
