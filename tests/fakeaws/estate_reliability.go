package fakeaws

import (
	"net/http"
	"strings"
	"time"
)

// Reliability shapes of the estate beside what the collector world serves
// every account: an ingest worker in the data account running one of its
// two tasks; databases (the CI database on a PostgreSQL major version near
// the end of standard support, the analytics database that just failed
// over); the network hub's six VPCs against a raised quota of seven, one of
// them shared into workloads; and stacks (a workloads stack stuck in
// UPDATE_ROLLBACK_FAILED, a data stack whose creation failed months ago and
// was never retried). An account without shapes of its own reads the world.

func init() {
	registerEstate(map[string]estateHandler{
		"ecs:ListServices":                  (*Server).estateECSServices,
		"ecs:DescribeServices":              (*Server).estateECSDescribeServices,
		"rds:DescribeDBInstances":           (*Server).estateDBInstances,
		"ec2:DescribeVpcs":                  (*Server).estateVPCs,
		"cloudformation:DescribeStacks":     (*Server).estateStacks,
		"cloudformation:ListStackResources": (*Server).estateStackResources,
	})
}

// Estate reliability identifiers tests assert on.
const (
	EstateBatchService    = "ingest-worker"
	EstateCIDatabase      = "ci-db"
	EstateFailedOverDB    = "analytics-db"
	EstateFailedStack     = "payments-infra"
	EstateRolledBackStack = "ingest-trial"
)

func (s *Server) estateWorld(writer http.ResponseWriter, call estateCall, handler worldHandler) {
	handler(s, writer, call.request, s.worldFor(call.request))
}

// ---- ECS ----

func (c estateCall) batchServiceARN() string {
	return c.arn("ecs", "service/"+WorldCluster+"/"+EstateBatchService)
}

func (s *Server) estateECSServices(writer http.ResponseWriter, call estateCall) {
	if call.account != EstateData || !call.home() {
		s.estateWorld(writer, call, (*Server).worldECSServices)
		return
	}
	writeJSONBody(writer, mustJSON(map[string]any{"serviceArns": []string{call.batchServiceARN()}}))
}

// estateECSDescribeServices: the ingest worker wants two tasks and runs
// one; its last rollout completed two days ago, so the missing task is not
// a deploy in flight.
func (s *Server) estateECSDescribeServices(writer http.ResponseWriter, call estateCall) {
	if call.account != EstateData || !call.home() {
		s.estateWorld(writer, call, (*Server).worldECSDescribeServices)
		return
	}
	// The deployment was created two days ago; its updatedAt moves each
	// time a task fails and is replaced, three minutes ago last.
	created, updated := call.now.Add(-48*time.Hour).Unix(), call.now.Add(-3*time.Minute).Unix()
	taskDefinition := call.arn("ecs", "task-definition/"+EstateBatchService+":17")
	writeJSONBody(writer, mustJSON(map[string]any{"services": []any{map[string]any{
		"serviceArn": call.batchServiceARN(), "serviceName": EstateBatchService, "clusterArn": call.arn("ecs", "cluster/"+WorldCluster),
		"status": "ACTIVE", "taskDefinition": taskDefinition, "desiredCount": 2, "runningCount": 1, "pendingCount": 0, "launchType": "FARGATE",
		"deployments": []any{map[string]any{
			"id": "ecs-svc/0000000000000000017", "status": "PRIMARY", "taskDefinition": taskDefinition, "desiredCount": 2, "runningCount": 1,
			"pendingCount": 0, "failedTasks": 3, "rolloutState": "COMPLETED", "rolloutStateReason": "ECS deployment ecs-svc/0000000000000000017 completed.",
			"createdAt": created, "updatedAt": updated,
		}},
	}}}))
}

// ---- RDS ----

type estateDatabase struct {
	id, engine, version string
}

func estateDatabases(account string) []estateDatabase {
	switch account {
	case EstateWorkloads:
		return []estateDatabase{{id: "orders-db", engine: "postgres", version: "16.4"}}
	case EstateShared:
		return []estateDatabase{{id: EstateCIDatabase, engine: "postgres", version: "13.15"}}
	case EstateData:
		return []estateDatabase{{id: EstateFailedOverDB, engine: "postgres", version: "16.4"}}
	}
	return nil
}

func (s *Server) estateDBInstances(writer http.ResponseWriter, call estateCall) {
	databases := estateDatabases(call.account)
	if databases == nil {
		s.estateWorld(writer, call, (*Server).worldDBInstances)
		return
	}
	members := ""
	if call.home() {
		for _, database := range databases {
			members += "<DBInstance>" + xmlText("DBInstanceIdentifier", database.id) + xmlText("DBInstanceArn", call.arn("rds", "db:"+database.id)) +
				xmlText("DBInstanceClass", "db.r6g.large") + xmlText("Engine", database.engine) + xmlText("EngineVersion", database.version) +
				xmlText("DBInstanceStatus", "available") + xmlText("MultiAZ", "true") + xmlText("AvailabilityZone", call.region+"a") +
				xmlText("PubliclyAccessible", "false") + xmlText("StorageEncrypted", "true") +
				"<DBSubnetGroup>" + xmlText("VpcId", estateVPC(call.account)) + "</DBSubnetGroup></DBInstance>"
		}
	}
	writeQuery(writer, "DescribeDBInstances", "<DBInstances>"+members+"</DBInstances>")
}

// ---- VPCs ----

// estateHubVPCs are the network hub's VPCs beside the world's: the transit
// VPC, egress, inspection, shared endpoints and DNS resolvers.
var estateHubVPCs = []string{"transit", "egress", "inspection", "endpoints", "dns"}

// EstateSharedVPC is the hub VPC the workloads account sees through a
// RAM share: DescribeVpcs lists it there with the hub as its owner.
const EstateSharedVPC = "vpc-0100000000000a0ff"

func (s *Server) estateVPCs(writer http.ResponseWriter, call estateCall) {
	if !call.home() || (call.account != EstateHub && call.account != EstateWorkloads) {
		s.estateWorld(writer, call, (*Server).worldVPCs)
		return
	}
	vpc := func(id, owner, cidr, name string) string {
		return "<item>" + xmlText("vpcId", id) + xmlText("ownerId", owner) + xmlText("state", "available") + xmlText("cidrBlock", cidr) +
			ec2TagSet([][2]string{{"Name", name}}) + "</item>"
	}
	items := vpc(WorldVPC, call.account, "10.0.0.0/16", "versus-vpc")
	if call.account == EstateWorkloads {
		items += vpc(EstateSharedVPC, EstateHub, "10.100.0.0/16", "hub-shared-services")
		writeEC2(writer, "DescribeVpcs", "<vpcSet>"+items+"</vpcSet>", "")
		return
	}
	for index, name := range estateHubVPCs {
		id := estateVPC(EstateHub)
		if index > 0 {
			id = "vpc-01000000000" + strings.Repeat("0", 4) + "a00" + itoa(index)
		}
		items += vpc(id, EstateHub, "10.10"+itoa(index)+".0.0/16", "hub-"+name)
	}
	writeEC2(writer, "DescribeVpcs", "<vpcSet>"+items+"</vpcSet>", "")
}

// ---- CloudFormation ----

type estateStack struct {
	name, status string
	age          time.Duration
}

// estateStacks are each account's stacks beside the world's: the
// StackSet-deployed landing-zone baseline everywhere, a workloads stack
// whose update failed and whose rollback failed too, and a data stack whose
// creation was rolled back months ago and never retried.
func estateStacks(account string) []estateStack {
	stacks := []estateStack{{name: "StackSet-lz-baseline-0a1b2c3d", status: "UPDATE_COMPLETE", age: days(40)}}
	switch account {
	case EstateWorkloads:
		stacks = append(stacks, estateStack{name: EstateFailedStack, status: "UPDATE_ROLLBACK_FAILED", age: 6 * time.Hour})
	case EstateData:
		stacks = append(stacks, estateStack{name: EstateRolledBackStack, status: "ROLLBACK_COMPLETE", age: days(120)},
			estateStack{name: "ingest-pipeline", status: "UPDATE_ROLLBACK_COMPLETE", age: days(8)})
	}
	return stacks
}

func (c estateCall) stackARN(name string) string {
	return c.arn("cloudformation", "stack/"+name+"/0e0e0e0e-"+c.account[8:12]+"-4000-8000-0000000000"+itoa(len(name)%90+10))
}

func (s *Server) estateStacks(writer http.ResponseWriter, call estateCall) {
	if !call.home() {
		s.estateWorld(writer, call, (*Server).worldStacks)
		return
	}
	w := s.worldFor(call.request)
	items := []string{xmlText("StackName", WorldStack) + xmlText("StackId", w.stackARN()) + xmlText("StackStatus", "CREATE_COMPLETE") +
		xmlText("CreationTime", iso(w.start.Add(-30*24*time.Hour)))}
	for _, stack := range estateStacks(call.account) {
		items = append(items, xmlText("StackName", stack.name)+xmlText("StackId", call.stackARN(stack.name))+xmlText("StackStatus", stack.status)+
			xmlText("CreationTime", iso(call.now.Add(-stack.age-days(30))))+xmlText("LastUpdatedTime", iso(call.now.Add(-stack.age))))
	}
	writeQuery(writer, "DescribeStacks", members("Stacks", items))
}

// estateStackResources: the estate's own stacks name no member the
// estate serves; the world's stack keeps its members.
func (s *Server) estateStackResources(writer http.ResponseWriter, call estateCall) {
	name := call.request.params.Get("StackName")
	for _, stack := range estateStacks(call.account) {
		if name == stack.name || name == call.stackARN(stack.name) {
			writeQuery(writer, "ListStackResources", "<StackResourceSummaries></StackResourceSummaries>")
			return
		}
	}
	s.estateWorld(writer, call, (*Server).worldStackResources)
}
