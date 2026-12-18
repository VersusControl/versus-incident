package estate_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/estate"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
)

// sharedEstate is four accounts of perAccount instances, each with a Name
// tag, a team tag, two tags already hidden and two links.
func sharedEstate(t *testing.T, perAccount int, allow *[]string) (*estate.Service, *snapshot.Store, int) {
	t.Helper()
	store := snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithTagAllowlist(func() []string { return *allow }))
	var scope []snapshot.ScopeAccount
	for index := range 4 {
		account := fmt.Sprintf("1234000008%02d", index)
		scope = append(scope, snapshot.ScopeAccount{Account: account, Regions: []string{listWest}})
		resources := make([]model.Resource, 0, perAccount)
		for item := range perAccount {
			name := fmt.Sprintf("web-%05d", item)
			resources = append(resources, model.Resource{ARN: fmt.Sprintf("arn:aws:ec2:%s:%s:instance/i-%017d", listWest, account, item), Service: "ec2",
				Type: "instance", Account: account, Region: listWest, Name: name,
				Tags:       map[string]string{model.NameTagKey: name, "team": "payments", "cost-center": model.RedactedValue, "owner": model.RedactedValue},
				Attributes: map[string]string{model.AttrVPC: "vpc-0a1b2c3d", model.AttrZone: listWest + "a"},
				Relations: []model.Relation{{Type: model.RelationInVPC, Target: "arn:aws:ec2:" + listWest + ":" + account + ":vpc/vpc-0a1b2c3d"},
					{Type: model.RelationInSubnet, Target: "arn:aws:ec2:" + listWest + ":" + account + ":subnet/subnet-0a1b2c3d"}}})
		}
		if _, err := store.Commit(model.Unit{Account: account, Region: listWest, Service: "ec2"}, snapshot.Candidate{Resources: resources}); err != nil {
			t.Fatal(err)
		}
	}
	service := estate.New(store, tenancy.DefaultOrgScope(), func(context.Context) ([]snapshot.ScopeAccount, bool, error) { return scope, true, nil })
	return service, store, 4 * perAccount
}

// A list page reads the cached views in place: it allocates a small,
// fixed amount per resource for its rows, never a copy of every resource
// with its tags, attributes and links, and keeps nothing once served.
func TestResourcesPageDoesNotCopyTheEstate(t *testing.T) {
	allow := []string{"team", model.NameTagKey}
	service, _, total := sharedEstate(t, 2000, &allow)
	ctx := context.Background()
	page := func() {
		if _, err := service.Resources(ctx, estate.ResourcesQuery{Sort: estate.SortName, Limit: 200}); err != nil {
			t.Fatal(err)
		}
	}
	page()
	// A copy of the estate cost about 48 allocations a resource (each
	// resource's tag, attribute and link copies and their entries).
	if allocs := testing.AllocsPerRun(3, page); allocs > 3*float64(total) {
		t.Errorf("a warm list page made %.0f allocations for %d resources; want at most 3 a resource", allocs, total)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range 10 {
		page()
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 2<<20 {
		t.Errorf("ten warm pages left the heap %d KB larger; want nothing kept", grown>>10)
	}
}

// Readers share the cached views and never change them: after many
// concurrent pages the stored estate reads exactly as before, and the live
// allowlist still hides a value on every read, then shows it again, so a
// redaction never wrote into the cache.
func TestConcurrentReadersNeverChangeTheSharedViews(t *testing.T) {
	allow := []string{"team", model.NameTagKey}
	service, store, _ := sharedEstate(t, 300, &allow)
	ctx := context.Background()
	digest := func() [32]byte {
		t.Helper()
		result, err := store.Resources(ctx, snapshot.Query{PolicyEntries: true})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(result.Resources)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(data)
	}
	before := digest()
	var wait sync.WaitGroup
	errs := make(chan error, 24)
	for reader := range 8 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for round := range 3 {
				var err error
				switch (reader + round) % 3 {
				case 0:
					_, err = service.Resources(ctx, estate.ResourcesQuery{Text: "web-0", TagKeyValues: []string{"team"}})
				case 1:
					_, err = service.Overview(ctx, estate.Scope{})
				default:
					_, err = service.Search(ctx, estate.SearchQuery{Text: "web"})
				}
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if digest() != before {
		t.Fatal("concurrent readers changed the stored estate")
	}

	allow = []string{"team"}
	list, err := service.Resources(ctx, estate.ResourcesQuery{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if item.Name != "" {
			t.Fatalf("%s name %q shown after the Name tag left the allowlist", item.ARN, item.Name)
		}
	}
	allow = []string{"team", model.NameTagKey}
	list, err = service.Resources(ctx, estate.ResourcesQuery{Limit: 1, Sort: estate.SortName})
	if err != nil || len(list.Items) != 1 || list.Items[0].Name != "web-00000" {
		t.Fatalf("name back on the allowlist = %+v, %v; want web-00000 shown again", list.Items, err)
	}
	if digest() != before {
		t.Fatal("a redaction changed the stored estate")
	}
}
