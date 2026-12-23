package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// minerParityLines is a fixed, varied set of log lines: JSON, klog, Java and
// Python stack lines, UUIDs, IPs, 0x hex, plain hex IDs, numbers and
// timestamps. Shapes repeat so templates merge and gain wildcards.
func minerParityLines() []string {
	return []string{
		`{"level":"info","msg":"request served","path":"/api/v1/orders","status":200,"duration_ms":12}`,
		`{"level":"info","msg":"request served","path":"/api/v1/orders","status":500,"duration_ms":987}`,
		`{"level":"error","msg":"db timeout","host":"10.0.3.17:5432","attempt":3}`,
		`{"level":"error","msg":"db timeout","host":"10.0.9.201:5432","attempt":4}`,
		`I1212 10:21:55.471023       1 controller.go:123] Reconciling pod default/web-7d9f8b6c5-x2x9q`,
		`I1212 10:21:56.002113       1 controller.go:123] Reconciling pod default/web-7d9f8b6c5-k8pqz`,
		`E1212 10:22:01.100000       1 reflector.go:138] failed to list *v1.Pod: connection refused`,
		`W1212 10:22:02.000001       7 lease.go:88] lease renew took 1523ms`,
		`Exception in thread "main" java.lang.NullPointerException: Cannot invoke "String.length()"`,
		`	at com.example.orders.OrderService.place(OrderService.java:42)`,
		`	at com.example.orders.OrderController.post(OrderController.java:118)`,
		`	at java.base/java.lang.Thread.run(Thread.java:833)`,
		`Caused by: java.sql.SQLTransientConnectionException: HikariPool-1 - Connection is not available, request timed out after 30000ms.`,
		`Traceback (most recent call last):`,
		`  File "/app/worker.py", line 77, in handle`,
		`  File "/app/worker.py", line 120, in fetch`,
		`KeyError: 'customer_id'`,
		`ValueError: invalid literal for int() with base 10: 'abc'`,
		`trace 3f2a9c1e-7b44-4d2e-9a10-55c0e1f2ab34 started for tenant acme`,
		`trace 0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0 started for tenant globex`,
		`connection from 192.168.1.10 accepted on port 8443`,
		`connection from 172.16.254.3 accepted on port 8443`,
		`panic at pc=0x7ffd3a2b1c40 sp=0xc000123f58`,
		`panic at pc=0x4005d0 sp=0xc0000a1e00`,
		`commit a94a8fe5ccb19ba61c4c0873d391e987982fbbd3 deployed to prod`,
		`commit 2fd4e1c67a2d28fced849ee1bb76e7391b93eb12 deployed to staging`,
		`request id deadbeefcafe finished`,
		`request id 0123456789ab finished`,
		`cache hit ratio 0.93 over 1200 keys`,
		`cache hit ratio 0.41 over 98 keys`,
		`retrying in 5 seconds (attempt 2 of 10)`,
		`retrying in 30 seconds (attempt 9 of 10)`,
		`2026-07-01 11:21:55,471 INFO worker started pid=4412`,
		`2026-07-02 08:00:01,002 INFO worker started pid=91`,
		`2026-07-01T11:21:55.123Z WARN disk usage 91% on /var/lib/data`,
		`2026-07-01T11:22:55.999Z WARN disk usage 97% on /var/lib/data`,
		`user=alice action=login result=ok src=10.1.1.1`,
		`user=bob action=login result=denied src=10.1.1.2`,
		`order ord_8f3k2 shipped via ups`,
		`order ord_77zzq shipped via fedex`,
		`password=<REDACTED:secret> rejected for svc-account`,
		`version v1.2.3 rolled out to 3/3 replicas`,
		`version v1.2.4 rolled out to 1/3 replicas`,
		`GET /healthz 200`,
		`GET /healthz 200`,
		`GET /readyz 503`,
		``,
		`   `,
	}
}

// minerParityGolden is what the main agent's miner (similarity 0.4, depth 4,
// 100 templates per leaf) returned for minerParityLines: ID, template and
// whether the line created the template.
var minerParityGolden = []string{
	"p-bdbd7bf49091\t{ \" level \" : \" info \" , \" msg \" : \" request served \" , \" path \" : \" <*> \" , \" status \" :200 , \" duration_ms \" :12 }\ttrue",
	"p-bdbd7bf49091\t{ \" level \" : \" info \" , \" msg \" : \" request served \" , \" path \" : \" <*> \" , \" status \" <*> , \" duration_ms \" <*> }\tfalse",
	"p-a6d1ef153739\t{ \" level \" : \" error \" , \" msg \" : \" db timeout \" , \" host \" : \" <*> \" , \" attempt \" :3 }\ttrue",
	"p-a6d1ef153739\t{ \" level \" : \" error \" , \" msg \" : \" db timeout \" , \" host \" : \" <*> \" , \" attempt \" <*> }\tfalse",
	"p-c16312515bf4\t<*> <*> <*> <*> ] Reconciling pod <*>\ttrue",
	"p-c16312515bf4\t<*> <*> <*> <*> ] Reconciling pod <*>\tfalse",
	"p-60785d99dbba\t<*> <*> <*> <*> ] failed to list *v1.Pod: connection refused\ttrue",
	"p-4cea685e6978\t<*> <*> <*> <*> ] lease renew took <*>\ttrue",
	"p-304ac7ba916e\tException in thread \" main \" java.lang.NullPointerException: Cannot invoke \" String.length ( ) \"\ttrue",
	"p-03e8fd70a3ed\tat com.example.orders.OrderService.place ( <*> )\ttrue",
	"p-df3d8695db11\tat com.example.orders.OrderController.post ( <*> )\ttrue",
	"p-cd6aee7d1111\tat java.base/java.lang.Thread.run ( <*> )\ttrue",
	"p-ca835634a121\tCaused by: java.sql.SQLTransientConnectionException: <*> - Connection is not available , request timed out after <*>\ttrue",
	"p-359e6b57ecf2\tTraceback ( most recent call last ) :\ttrue",
	"p-838adb398e76\tFile \" /app/worker.py \" , line <*> , in handle\ttrue",
	"p-838adb398e76\tFile \" /app/worker.py \" , line <*> , in <*>\tfalse",
	"p-6062b419493b\tKeyError: 'customer_id'\ttrue",
	"p-e946f2192fca\tValueError: invalid literal for int ( ) with base 10: 'abc'\ttrue",
	"p-ea7f757a4f3f\ttrace <*> started for tenant acme\ttrue",
	"p-ea7f757a4f3f\ttrace <*> started for tenant <*>\tfalse",
	"p-7ab2eca591f9\tconnection from <*> accepted on port <*>\ttrue",
	"p-7ab2eca591f9\tconnection from <*> accepted on port <*>\tfalse",
	"p-16da8c4b295d\tpanic at pc = <*> sp = <*>\ttrue",
	"p-16da8c4b295d\tpanic at pc = <*> sp = <*>\tfalse",
	"p-491d6e21da2f\tcommit <*> deployed to prod\ttrue",
	"p-491d6e21da2f\tcommit <*> deployed to <*>\tfalse",
	"p-c173a336e9d6\trequest id deadbeefcafe finished\ttrue",
	"p-d4855edf142e\trequest id <*> finished\ttrue",
	"p-f1a20b486ad4\tcache hit ratio <*> over <*> keys\ttrue",
	"p-f1a20b486ad4\tcache hit ratio <*> over <*> keys\tfalse",
	"p-7af4ffcbab36\tretrying in <*> seconds ( attempt <*> of <*> )\ttrue",
	"p-7af4ffcbab36\tretrying in <*> seconds ( attempt <*> of <*> )\tfalse",
	"p-4fb5fd253b58\t<*> <*> , <*> INFO worker started pid = <*>\ttrue",
	"p-4fb5fd253b58\t<*> <*> , <*> INFO worker started pid = <*>\tfalse",
	"p-88ab46b4791f\t<*> WARN disk usage 91% on /var/lib/data\ttrue",
	"p-88ab46b4791f\t<*> WARN disk usage <*> on /var/lib/data\tfalse",
	"p-6fe478f1eb5b\tuser = alice action = login result = ok src = <*>\ttrue",
	"p-0a33f9ddf043\tuser = bob action = login result = denied src = <*>\ttrue",
	"p-5fd4240aacf3\torder <*> shipped via ups\ttrue",
	"p-5fd4240aacf3\torder <*> shipped via <*>\tfalse",
	"p-d87f78d44b5d\tpassword = <*> rejected for svc-account\ttrue",
	"p-b0ea068dcf99\tversion <*> rolled out to 3/3 replicas\ttrue",
	"p-b0ea068dcf99\tversion <*> rolled out to <*> replicas\tfalse",
	"p-2cfd78a9b4de\tGET /healthz <*>\ttrue",
	"p-2cfd78a9b4de\tGET /healthz <*>\tfalse",
	"p-b0134cab4b48\tGET /readyz <*>\ttrue",
	"\t\tfalse",
	"\t\tfalse",
	"p-03e8fd70a3ed\tat com.example.orders.OrderService.place ( <*> )\t1",
	"p-0a33f9ddf043\tuser = bob action = login result = denied src = <*>\t1",
	"p-16da8c4b295d\tpanic at pc = <*> sp = <*>\t2",
	"p-2cfd78a9b4de\tGET /healthz <*>\t2",
	"p-304ac7ba916e\tException in thread \" main \" java.lang.NullPointerException: Cannot invoke \" String.length ( ) \"\t1",
	"p-359e6b57ecf2\tTraceback ( most recent call last ) :\t1",
	"p-491d6e21da2f\tcommit <*> deployed to <*>\t2",
	"p-4cea685e6978\t<*> <*> <*> <*> ] lease renew took <*>\t1",
	"p-4fb5fd253b58\t<*> <*> , <*> INFO worker started pid = <*>\t2",
	"p-5fd4240aacf3\torder <*> shipped via <*>\t2",
	"p-6062b419493b\tKeyError: 'customer_id'\t1",
	"p-60785d99dbba\t<*> <*> <*> <*> ] failed to list *v1.Pod: connection refused\t1",
	"p-6fe478f1eb5b\tuser = alice action = login result = ok src = <*>\t1",
	"p-7ab2eca591f9\tconnection from <*> accepted on port <*>\t2",
	"p-7af4ffcbab36\tretrying in <*> seconds ( attempt <*> of <*> )\t2",
	"p-838adb398e76\tFile \" /app/worker.py \" , line <*> , in <*>\t2",
	"p-88ab46b4791f\t<*> WARN disk usage <*> on /var/lib/data\t2",
	"p-a6d1ef153739\t{ \" level \" : \" error \" , \" msg \" : \" db timeout \" , \" host \" : \" <*> \" , \" attempt \" <*> }\t2",
	"p-b0134cab4b48\tGET /readyz <*>\t1",
	"p-b0ea068dcf99\tversion <*> rolled out to <*> replicas\t2",
	"p-bdbd7bf49091\t{ \" level \" : \" info \" , \" msg \" : \" request served \" , \" path \" : \" <*> \" , \" status \" <*> , \" duration_ms \" <*> }\t2",
	"p-c16312515bf4\t<*> <*> <*> <*> ] Reconciling pod <*>\t2",
	"p-c173a336e9d6\trequest id deadbeefcafe finished\t1",
	"p-ca835634a121\tCaused by: java.sql.SQLTransientConnectionException: <*> - Connection is not available , request timed out after <*>\t1",
	"p-cd6aee7d1111\tat java.base/java.lang.Thread.run ( <*> )\t1",
	"p-d4855edf142e\trequest id <*> finished\t1",
	"p-d87f78d44b5d\tpassword = <*> rejected for svc-account\t1",
	"p-df3d8695db11\tat com.example.orders.OrderController.post ( <*> )\t1",
	"p-e946f2192fca\tValueError: invalid literal for int ( ) with base 10: 'abc'\t1",
	"p-ea7f757a4f3f\ttrace <*> started for tenant <*>\t2",
	"p-f1a20b486ad4\tcache hit ratio <*> over <*> keys\t2",
}

// minerParityGeneratedDigest is the SHA-256 over every result of a 3000-line
// generated run with two templates per leaf, so the per-leaf eviction path is
// held too.
const minerParityGeneratedDigest = "de56be0c368c1cb58fef4e5a7a4b12c48027fdaa397e5891fe4dc5aa4f607998"

func minerParityGenerated(count int) []string {
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot"}
	state := uint64(7)
	next := func(n int) int {
		state = state*6364136223846793005 + 1442695040888963407
		return int((state >> 33) % uint64(n))
	}
	lines := make([]string, count)
	for index := range lines {
		switch next(5) {
		case 4:
			// Under the similarity threshold of each other, so templates
			// compete within one leaf and the full leaf evicts.
			parts := []string{"audit", "event", "for", "all"}
			for range 12 {
				parts = append(parts, string(rune('a'+next(26)))+"q")
			}
			lines[index] = strings.Join(parts, " ")
		case 0:
			lines[index] = "audit a b c " + words[next(6)] + " " + words[next(6)] + " " + words[next(6)] + " " + words[next(6)]
		case 1:
			lines[index] = "audit a b c " + strconv.Itoa(next(50)) + " " + words[next(6)] + " x" + strconv.Itoa(next(9))
		case 2:
			lines[index] = "job " + words[next(6)] + " " + words[next(6)] + " done in " + strconv.Itoa(next(900)) + "ms"
		default:
			lines[index] = fmt.Sprintf("id %x seen at %d by %s", next(1<<20), next(1000), words[next(6)])
		}
	}
	return lines
}

func minerParityRecord(id, template string, isNew bool) string {
	return id + "\t" + template + "\t" + strconv.FormatBool(isNew)
}

// The main agent's miner gives the same IDs, templates and new flags it
// always gave, so a stored catalog keeps matching after an upgrade.
func TestMinerKeepsTheMainAgentsTemplatesAndIDs(t *testing.T) {
	miner := NewMiner(0.4, 4, 100)
	got := []string{}
	for _, line := range minerParityLines() {
		got = append(got, minerParityRecord(miner.Cluster(line)))
	}
	snapshot := []string{}
	for _, cluster := range miner.Snapshot() {
		snapshot = append(snapshot, cluster.ID+"\t"+strings.Join(cluster.Tokens, " ")+"\t"+strconv.Itoa(cluster.Size))
	}
	slices.Sort(snapshot)
	got = append(got, snapshot...)
	if !slices.Equal(got, minerParityGolden) {
		for index := range max(len(got), len(minerParityGolden)) {
			var have, want string
			if index < len(got) {
				have = got[index]
			}
			if index < len(minerParityGolden) {
				want = minerParityGolden[index]
			}
			if have != want {
				t.Errorf("result %d:\n got  %q\n want %q", index, have, want)
			}
		}
		t.FailNow()
	}

	small := NewMiner(0.4, 4, 2)
	digest := sha256.New()
	for _, line := range minerParityGenerated(3000) {
		fmt.Fprintln(digest, minerParityRecord(small.Cluster(line)))
	}
	snapshot = snapshot[:0]
	for _, cluster := range small.Snapshot() {
		snapshot = append(snapshot, cluster.ID+"\t"+strings.Join(cluster.Tokens, " ")+"\t"+strconv.Itoa(cluster.Size))
	}
	slices.Sort(snapshot)
	fmt.Fprintln(digest, strings.Join(snapshot, "\n"))
	if sum := hex.EncodeToString(digest.Sum(nil)); sum != minerParityGeneratedDigest {
		t.Fatalf("generated run digest = %s, want %s", sum, minerParityGeneratedDigest)
	}
}
