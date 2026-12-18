package estate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/grouping"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

const cacheRegion = "eu-west-1"

type cacheFixture struct {
	service  *Service
	store    *snapshot.Store
	provider storage.Provider
	allow    []string
	accounts []string
}

// newCacheFixture is three accounts of perAccount functions with a team
// tag and a VPC link, and the label and correction stores wired.
func newCacheFixture(t *testing.T, perAccount int) *cacheFixture {
	t.Helper()
	fixture := &cacheFixture{provider: storage.NewMemory(), allow: []string{"team"}}
	fixture.store = snapshot.New(fixture.provider, tenancy.DefaultOrgScope(), snapshot.WithTagAllowlist(func() []string { return fixture.allow }))
	var scope []snapshot.ScopeAccount
	for index := range 3 {
		account := fmt.Sprintf("1234000007%02d", index)
		fixture.accounts = append(fixture.accounts, account)
		scope = append(scope, snapshot.ScopeAccount{Account: account, Name: "acct-" + account[10:], Regions: []string{cacheRegion}})
		fixture.commit(t, account, perAccount, "fn")
	}
	labels, _ := storage.AWSAccountLabelsOf(fixture.provider)
	corrections, _ := storage.AWSGroupCorrectionsOf(fixture.provider)
	fixture.service = New(fixture.store, tenancy.DefaultOrgScope(), func(context.Context) ([]snapshot.ScopeAccount, bool, error) { return scope, true, nil },
		WithAccountLabels(labels), WithGroupCorrections(corrections))
	return fixture
}

func (fixture *cacheFixture) commit(t *testing.T, account string, count int, prefix string) {
	t.Helper()
	resources := make([]model.Resource, 0, count)
	for item := range count {
		resources = append(resources, model.Resource{ARN: fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s-%04d", cacheRegion, account, prefix, item),
			Service: "lambda", Type: "function", Account: account, Region: cacheRegion, Name: fmt.Sprintf("%s-%04d", prefix, item),
			Tags:       map[string]string{"team": "payments", "owner": "someone"},
			Attributes: map[string]string{model.AttrVPC: "vpc-0a1b2c3d", model.AttrStackName: "shop-" + account[9:]},
			Relations:  []model.Relation{{Type: model.RelationInVPC, Target: "arn:aws:ec2:" + cacheRegion + ":" + account + ":vpc/vpc-0a1b2c3d"}}})
	}
	if _, err := fixture.store.Commit(model.Unit{Account: account, Region: cacheRegion, Service: "lambda"}, snapshot.Candidate{Resources: resources}); err != nil {
		t.Fatal(err)
	}
}

func (fixture *cacheFixture) builds() (int, int) {
	return fixture.service.keptBuilds.builds, fixture.service.drawnBuilds.builds
}

// A warm Overview or Topology over unchanged reads rebuilds nothing and
// allocates a small part of what a cold one does.
func TestWarmOverviewAndTopologyRebuildNothing(t *testing.T) {
	fixture := newCacheFixture(t, 1500)
	ctx := context.Background()
	overview := func() {
		if _, err := fixture.service.Overview(ctx, Scope{}); err != nil {
			t.Fatal(err)
		}
	}
	topology := func() {
		if _, err := fixture.service.Topology(ctx, TopologyQuery{Level: LevelGroups, Account: fixture.accounts[0]}); err != nil {
			t.Fatal(err)
		}
	}
	cold := func(read func()) func() {
		return func() {
			fixture.service.keptBuilds, fixture.service.drawnBuilds = newBuildCache[keptBuild](), newBuildCache[drawnBuild]()
			read()
		}
	}
	for name, read := range map[string]func(){"overview": overview, "topology": topology} {
		read()
		kept, drawn := fixture.builds()
		read()
		if keptNow, drawnNow := fixture.builds(); keptNow != kept || drawnNow != drawn {
			t.Errorf("%s: a second identical read built %d kept and %d drawn; want none", name, keptNow-kept, drawnNow-drawn)
		}
		warm := testing.AllocsPerRun(3, read)
		coldAllocs := testing.AllocsPerRun(3, cold(read))
		if warm*4 > coldAllocs {
			t.Errorf("%s: a warm read made %.0f allocations, a cold one %.0f; want the warm one under a quarter", name, warm, coldAllocs)
		}
	}
}

// A commit, a label change, a correction change and an allowlist change
// each build again, and the page shows the change.
func TestBuildsFollowEveryInput(t *testing.T) {
	fixture := newCacheFixture(t, 20)
	ctx := context.Background()
	labels, _ := storage.AWSAccountLabelsOf(fixture.provider)
	corrections, _ := storage.AWSGroupCorrectionsOf(fixture.provider)
	read := func() Overview {
		t.Helper()
		view, err := fixture.service.Overview(ctx, Scope{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.service.Topology(ctx, TopologyQuery{Level: LevelGroups, Account: fixture.accounts[0]}); err != nil {
			t.Fatal(err)
		}
		return view
	}
	read()
	for _, change := range []struct {
		name   string
		apply  func()
		kept   bool
		verify func(Overview) bool
	}{
		{"a commit", func() { fixture.commit(t, fixture.accounts[0], 25, "fn") }, true,
			func(view Overview) bool { return view.Summary.Resources != nil && *view.Summary.Resources == 25+40 }},
		{"a label change", func() {
			if _, err := labels.PutAWSAccountLabel(ctx, tenancy.DefaultOrgScope(), storage.AWSAccountLabel{AccountID: "999988887777", Label: "known",
				Name: "partner", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, false, nil},
		{"a correction change", func() {
			groups, err := fixture.service.Topology(ctx, TopologyQuery{Level: LevelGroups, Account: fixture.accounts[1]})
			if err != nil {
				t.Fatal(err)
			}
			group := ""
			for _, node := range groups.Nodes {
				if node.Kind == NodeKindGroup && node.Group != grouping.UngroupedID {
					group = node.Group
				}
			}
			if group == "" {
				t.Fatalf("no group to rename in %+v", groups.Nodes)
			}
			if _, err := corrections.PutAWSGroupCorrection(ctx, tenancy.DefaultOrgScope(), storage.AWSGroupCorrection{AccountID: fixture.accounts[1],
				Kind: grouping.CorrectionRename, GroupID: group, Name: "renamed", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}, false, nil},
		{"an allowlist change", func() { fixture.allow = []string{"team", "owner"} }, true, nil},
	} {
		kept, drawn := fixture.builds()
		change.apply()
		view := read()
		keptNow, drawnNow := fixture.builds()
		if drawnNow == drawn || change.kept && keptNow == kept {
			t.Errorf("%s: built %d kept and %d drawn; want a new build", change.name, keptNow-kept, drawnNow-drawn)
		}
		if change.verify != nil && !change.verify(view) {
			t.Errorf("%s: overview %+v does not show the change", change.name, view.Summary)
		}
	}
	groups, err := fixture.service.Topology(ctx, TopologyQuery{Level: LevelGroups, Account: fixture.accounts[1]})
	if err != nil {
		t.Fatal(err)
	}
	renamed := false
	for _, node := range groups.Nodes {
		renamed = renamed || node.Kind == NodeKindGroup && node.Name == "renamed"
	}
	if !renamed {
		t.Error("the correction does not show on the groups view")
	}
}

// The narrowing a request applies on top of a shared build comes out as
// it would from a fresh one: the scope bar and the caller's account scope.
func TestScopedPagesComeRightFromTheCache(t *testing.T) {
	fixture := newCacheFixture(t, 10)
	ctx := context.Background()
	if _, err := fixture.service.Overview(ctx, Scope{}); err != nil {
		t.Fatal(err)
	}
	one, err := fixture.service.Overview(ctx, Scope{Accounts: []string{fixture.accounts[2]}})
	if err != nil {
		t.Fatal(err)
	}
	if one.Summary.Resources == nil || *one.Summary.Resources != 10 || len(one.Accounts) != 1 || one.Accounts[0].ID != fixture.accounts[2] {
		t.Errorf("one-account overview from the cache = %+v, %+v", one.Summary, one.Accounts)
	}
	scoped := core.WithCallerAuthorization(ctx, core.CallerAuthorization{Authenticated: true, Accounts: &core.AccountScope{IDs: fixture.accounts[:1]}})
	mine, err := fixture.service.Overview(scoped, Scope{})
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, entry := range mine.ResourceTypes {
		sum += entry.Count
	}
	if mine.Summary.Resources == nil || *mine.Summary.Resources != 10 || sum != 10 {
		t.Errorf("caller-scoped overview from the cache = %+v types %+v; want 10", mine.Summary, mine.ResourceTypes)
	}
	again, err := fixture.service.Overview(ctx, Scope{})
	if err != nil || again.Summary.Resources == nil || *again.Summary.Resources != 30 {
		t.Errorf("the whole estate after scoped reads = %+v, %v; want 30", again.Summary, err)
	}
}

// Concurrent Overview and Topology readers share one build and never
// change it.
func TestConcurrentReadersNeverChangeTheSharedBuild(t *testing.T) {
	fixture := newCacheFixture(t, 50)
	ctx := context.Background()
	if _, err := fixture.service.Overview(ctx, Scope{}); err != nil {
		t.Fatal(err)
	}
	digest := func() [32]byte {
		t.Helper()
		fixture.service.drawnBuilds.mu.Lock()
		defer fixture.service.drawnBuilds.mu.Unlock()
		fixture.service.keptBuilds.mu.Lock()
		defer fixture.service.keptBuilds.mu.Unlock()
		var parts []any
		for _, key := range fixture.service.drawnBuilds.order {
			build := fixture.service.drawnBuilds.entries[key]
			parts = append(parts, key, build.graph, build.groups, build.resources, build.nodeIndex)
		}
		for _, key := range fixture.service.keptBuilds.order {
			parts = append(parts, key, fixture.service.keptBuilds.entries[key].kept)
		}
		if len(parts) == 0 {
			t.Fatal("nothing cached to compare")
		}
		data, err := json.Marshal(parts)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(data)
	}
	before := digest()
	var wait sync.WaitGroup
	for reader := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for round := range 3 {
				switch (reader + round) % 3 {
				case 0:
					_, _ = fixture.service.Overview(ctx, Scope{})
				case 1:
					_, _ = fixture.service.Topology(ctx, TopologyQuery{Level: LevelGroups, Account: fixture.accounts[reader%3]})
				default:
					_, _ = fixture.service.Topology(ctx, TopologyQuery{Level: LevelFocus,
						Ref: fmt.Sprintf("arn:aws:lambda:%s:%s:function:fn-0001", cacheRegion, fixture.accounts[reader%3])})
				}
			}
		}()
	}
	wait.Wait()
	if digest() != before {
		t.Fatal("concurrent readers changed a shared build")
	}
}

// Requests that miss together make one build and share it.
func TestRequestsThatMissTogetherBuildOnce(t *testing.T) {
	cache := newBuildCache[int]()
	joined := make(chan struct{}, 5)
	cache.joined = joined
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	builds := 0
	var mu sync.Mutex
	build := func() (*int, error) {
		mu.Lock()
		builds++
		mu.Unlock()
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		value := 7
		return &value, nil
	}
	var wait sync.WaitGroup
	results := make(chan *int, 6)
	wait.Add(1)
	go func() {
		defer wait.Done()
		value, _ := cache.get("k", "s", build)
		results <- value
	}()
	<-started
	for range 5 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			value, _ := cache.get("k", "s", build)
			results <- value
		}()
	}
	// Every waiter joins the build under way before it ends.
	for range 5 {
		select {
		case <-joined:
		case <-time.After(time.Minute):
			t.Fatal("a request did not join the build under way")
		}
	}
	close(release)
	wait.Wait()
	close(results)
	for value := range results {
		if value == nil || *value != 7 {
			t.Fatalf("a request got %v; want the shared build", value)
		}
	}
	if builds != 1 {
		t.Fatalf("six requests made %d builds; want 1", builds)
	}
}

// One request reads the allowlist once and keys and redacts its build by
// that one answer: an allowlist that widens for a moment mid-request
// never leaves a wider build under the narrower key.
func TestOneAllowlistPerRequestForKeyAndRedaction(t *testing.T) {
	provider := storage.NewMemory()
	var mu sync.Mutex
	reads := 0
	narrow, wide := []string{"team"}, []string{"team", model.NameTagKey}
	allowlist := func() []string {
		mu.Lock()
		defer mu.Unlock()
		reads++
		if reads == 2 {
			return wide
		}
		return narrow
	}
	store := snapshot.New(provider, tenancy.DefaultOrgScope(), snapshot.WithTagAllowlist(allowlist))
	account := "123400000790"
	arn := "arn:aws:ec2:" + cacheRegion + ":" + account + ":instance/i-0secret"
	if _, err := store.Commit(model.Unit{Account: account, Region: cacheRegion, Service: "ec2"}, snapshot.Candidate{Resources: []model.Resource{
		{ARN: arn, Service: "ec2", Type: "instance", Account: account, Region: cacheRegion, Name: "secret-host",
			Tags: map[string]string{model.NameTagKey: "secret-host"}}}}); err != nil {
		t.Fatal(err)
	}
	service := New(store, tenancy.DefaultOrgScope(), func(context.Context) ([]snapshot.ScopeAccount, bool, error) {
		return []snapshot.ScopeAccount{{Account: account, Regions: []string{cacheRegion}}}, true, nil
	})
	for request := range 3 {
		list, err := service.Resources(context.Background(), ResourcesQuery{})
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		widened := reads == 2
		mu.Unlock()
		for _, item := range list.Items {
			if item.Name == "secret-host" && !(widened && request == 1) {
				t.Fatalf("request %d (allowlist reads %d) shows the hidden name", request, reads)
			}
		}
	}
}

// A resource stored under two accounts counts once, under the first, as
// the groups count it, so the type counts add up to the resource count
// for a caller who reads only the second account.
func TestListedResourcesCountAnARNOnceAsTheGroupsDo(t *testing.T) {
	first, second := "123400000791", "123400000792"
	shared := "arn:aws:s3:::shared-bucket"
	read := estateRead{
		kept: []model.Resource{
			{ARN: shared, Service: "s3", Type: "bucket", Account: first, Region: model.GlobalRegion},
			{ARN: shared, Service: "s3", Type: "bucket", Account: second, Region: model.GlobalRegion},
			{ARN: "arn:aws:s3:::own", Service: "s3", Type: "bucket", Account: second, Region: model.GlobalRegion},
		},
		byID:     map[string]*accountState{first: {read: ReadFull}, second: {read: ReadFull}},
		selected: map[string]bool{first: true, second: true},
	}
	groups := grouping.Build(read.kept, nil, nil, grouping.Options{})
	members := 0
	for _, group := range groups.Groups {
		if group.Account == second {
			members += len(group.Members)
		}
	}
	listed := read.listedResources(map[string]bool{second: true})
	if len(listed) != members {
		t.Fatalf("listed %d for the second account; the groups hold %d", len(listed), members)
	}
}

// A key that cannot be made is never shared: each such read builds its
// own.
func TestUnencodableKeyIsNeverShared(t *testing.T) {
	cache := newBuildCache[int]()
	key := buildKey(func() {})
	builds := 0
	for range 2 {
		value, err := cache.get(key, "s", func() (*int, error) {
			builds++
			made := builds
			return &made, nil
		})
		if err != nil || value == nil {
			t.Fatal(err)
		}
	}
	if builds != 2 || len(cache.entries) != 0 {
		t.Fatalf("an empty key: %d builds, %d cached; want 2 and none", builds, len(cache.entries))
	}
}

// A newer build for a scope replaces the older one at once, and repeated
// commits keep one entry per scope.
func TestNewerBuildReplacesTheScopesOlderOne(t *testing.T) {
	fixture := newCacheFixture(t, 5)
	ctx := context.Background()
	for round := range 6 {
		fixture.commit(t, fixture.accounts[round%3], 5+round, "fn")
		if _, err := fixture.service.Overview(ctx, Scope{}); err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.service.Overview(ctx, Scope{Region: cacheRegion}); err != nil {
			t.Fatal(err)
		}
		if kept, drawn := len(fixture.service.keptBuilds.entries), len(fixture.service.drawnBuilds.entries); kept != 2 || drawn != 2 {
			t.Fatalf("round %d: %d kept and %d drawn builds held; want one per scope, 2 each", round, kept, drawn)
		}
	}
	cache := newBuildCache[int]()
	for generation := range 3 {
		value := generation
		if _, err := cache.get(fmt.Sprintf("g%d", generation), "one scope", func() (*int, error) { return &value, nil }); err != nil {
			t.Fatal(err)
		}
		if len(cache.entries) != 1 || cache.entries[fmt.Sprintf("g%d", generation)] == nil {
			t.Fatalf("generation %d: entries %v; want the newest alone", generation, cache.order)
		}
	}
}

// A build that fails gives every request waiting for it the error and no
// value, never a partial one.
func TestFailedBuildGivesWaitersNoValue(t *testing.T) {
	cache := newBuildCache[int]()
	joined := make(chan struct{}, 1)
	cache.joined = joined
	release := make(chan struct{})
	started := make(chan struct{})
	failed := errors.New("build failed")
	go func() {
		_, _ = cache.get("k", "s", func() (*int, error) {
			close(started)
			<-release
			partial := 3
			return &partial, failed
		})
	}()
	<-started
	type answer struct {
		value *int
		err   error
	}
	waiter := make(chan answer, 1)
	go func() {
		value, err := cache.get("k", "s", func() (*int, error) { t.Error("the waiter built"); return nil, nil })
		waiter <- answer{value, err}
	}()
	select {
	case <-joined:
	case <-time.After(time.Minute):
		t.Fatal("the waiter did not join the build under way")
	}
	close(release)
	got := <-waiter
	if !errors.Is(got.err, failed) || got.value != nil {
		t.Fatalf("waiter got %v, %v; want no value and the build's error", got.value, got.err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("a failed build was cached: %v", cache.order)
	}
}
