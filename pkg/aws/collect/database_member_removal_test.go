package collect

import (
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	rdstypes "github.com/aws/aws-sdk-go-v2/service/rds/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// A writer whose name says nothing of its cluster: CloudTrail's record of
// its deletion names the cluster in the response, which the change keeps
// as a resource, so the cluster's failover is planned.
func TestDeletionNamingItsClusterExplainsTheFailover(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	inventory := auroraInventory()
	inventory.members = map[string][]string{auroraCluster: {auroraReader}}
	const writer = "arn:aws:rds:eu-south-2:123400000002:db:writer-blue"
	removed := model.Change{ID: "delete-writer", Time: now.Add(-3*time.Hour - time.Minute), Service: "rds", EventName: "DeleteDBInstance",
		Resources: []string{writer, auroraCluster}}
	failover := []rdstypes.Event{{SourceArn: aws.String(auroraCluster), Message: aws.String("Completed failover to DB instance: payments-db-2"),
		EventCategories: []string{"failover"}, Date: aws.Time(now.Add(-3 * time.Hour))}}
	trail := newTrail(snapshot.ChangesResult{Complete: true, Changes: []model.Change{removed}}, nil, inventory)
	if judged := judgeDatabaseEvents(failover, inventory, trail, trail, now); len(judged) != 0 {
		t.Fatalf("failover after a deletion naming its cluster: judged %+v; want planned", judged)
	}
	// The same deletion known from the inventory: the writer is still a
	// listed member.
	removed.Resources = []string{writer}
	inventory.members = map[string][]string{auroraCluster: {auroraReader, writer}}
	trail = newTrail(snapshot.ChangesResult{Complete: true, Changes: []model.Change{removed}}, nil, inventory)
	if judged := judgeDatabaseEvents(failover, inventory, trail, trail, now); len(judged) != 0 {
		t.Fatalf("failover after deleting a listed member: judged %+v; want planned", judged)
	}
	// Only an Aurora instance can have been a cluster's member. Neither
	// the change nor the inventory naming the cluster, the deletion's
	// engine decides: from CloudTrail's response, or else the instance's
	// stored record.
	inventory.members = map[string][]string{auroraCluster: {auroraReader}}
	judgeAfter := func(fields map[string]string) []model.DatabaseEventFact {
		deletion := removed
		deletion.Fields = fields
		trail := newTrail(snapshot.ChangesResult{Complete: true, Changes: []model.Change{deletion}}, nil, inventory)
		return judgeDatabaseEvents(failover, inventory, trail, trail, now)[auroraCluster]
	}
	if judged := judgeAfter(map[string]string{"engine": "aurora-mysql"}); len(judged) != 1 || judged[0].Class != model.DatabaseEventUnproven {
		t.Fatalf("failover after deleting an Aurora instance of unknown cluster: judged %+v; want not proven", judged)
	}
	if judged := judgeAfter(map[string]string{"engine": "postgres"}); len(judged) != 1 || judged[0].Class != model.DatabaseEventUnplanned {
		t.Fatalf("failover after deleting a standalone PostgreSQL instance: judged %+v; want unplanned (high)", judged)
	}
	if judged := judgeAfter(nil); len(judged) != 1 || judged[0].Class != model.DatabaseEventUnplanned {
		t.Fatalf("failover after deleting an instance of unknown engine and no record: judged %+v; want unplanned (no effect)", judged)
	}
	inventory.engines = map[string]string{writer: "aurora-postgresql"}
	if judged := judgeAfter(nil); len(judged) != 1 || judged[0].Class != model.DatabaseEventUnproven {
		t.Fatalf("failover after deleting an instance the inventory records as Aurora: judged %+v; want not proven", judged)
	}
	inventory.engines = nil
	// With no deletion at all, the failover is unplanned.
	trail = newTrail(snapshot.ChangesResult{Complete: true}, nil, inventory)
	if judged := judgeDatabaseEvents(failover, inventory, trail, trail, now); len(judged[auroraCluster]) != 1 || judged[auroraCluster][0].Class != model.DatabaseEventUnplanned {
		t.Fatalf("failover with no deletion: judged %+v; want unplanned", judged)
	}
}
