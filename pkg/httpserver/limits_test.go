package httpserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"
)

// echo answers with the body its handler reads.
func echo(c *fiber.Ctx) error {
	if left := c.Get(fiber.HeaderContentEncoding); left != "" {
		return c.Status(fiber.StatusTeapot).SendString("encoding left: " + left)
	}
	return c.Send(bytes.Clone(c.Body()))
}

func echoApp(options Options, budgets *budgets) *fiber.App {
	app := newApp(options, budgets)
	app.All("/*", echo)
	return app
}

func signedInByHeader(c *fiber.Ctx) bool { return c.Get("X-Test-Session") == "yes" }

// Every kind of route takes a body at its limit, plain or gzip, and refuses one
// byte more, however the path is spelled.
func TestBodyLimitPerRoute(t *testing.T) {
	app := echoApp(Options{
		SNSPath:  "/Hooks/SNS",
		SignedIn: signedInByHeader,
		Routes:   []Route{{Path: "/extra/login", Kind: SignIn}, {Path: "/extra", Prefix: true, Kind: AdminJSON}},
	}, newBudgets())
	for _, test := range []struct {
		path  string
		limit int
		in    bool
	}{
		{"/healthz", noBodyBytes, false},
		{"/assets/index.js", noBodyBytes, false},
		{"/", noBodyBytes, false},
		{"/api/auth/gateway-session", signInBytes, false},
		{"/API/auth/Gateway-Session//", signInBytes, false},
		{"/extra/login", signInBytes, false},
		{"/EXTRA/login/", signInBytes, false},
		{"/extra/other", adminBytes, false},
		{"/api/admin/chat/sessions/1/messages", chatBytes, true},
		{"/API/V1/agent/sessions/1/turns/", chatBytes, true},
		{"/api/admin/teams", adminBytes, true},
		{"/api/incidents", 1 << 20, false},
		{"/API/Incidents//", 1 << 20, false},
		{"/api/incidents/other", adminBytes, false},
		{"/hooks/sns", snsBytes, false},
		{"/HOOKS/sns/", snsBytes, false},
		{"/api/agent/runbooks", adminBytes, false},
		{"/api/agent/runbooks", uploadBytes, true},
	} {
		session := []string{}
		if test.in {
			session = []string{"X-Test-Session", "yes"}
		}
		at := bytes.Repeat([]byte("a"), test.limit)
		over := append(at, 'a')
		for _, gzipped := range []bool{false, true} {
			header, atBody, overBody := session, at, over
			if gzipped {
				header, atBody, overBody = append(session, "Content-Encoding", "gzip"), gzipBytes(t, at), gzipBytes(t, over)
			}
			if resp, answer := post(t, app, test.path, atBody, header...); resp.StatusCode != 200 || answer != string(at) {
				t.Errorf("%s gzip=%t signed in=%t: %d bytes answered %d, want 200", test.path, gzipped, test.in, len(at), resp.StatusCode)
			}
			resp, answer := post(t, app, test.path, overBody, header...)
			if resp.StatusCode != fiber.StatusRequestEntityTooLarge || !strings.HasPrefix(answer, `{"error":"`) {
				t.Errorf("%s gzip=%t signed in=%t: %d bytes answered %d %.60q, want 413", test.path, gzipped, test.in, len(over), resp.StatusCode, answer)
			}
		}
	}
}

func TestAlertLimitsAreConfigurable(t *testing.T) {
	app := echoApp(Options{MaxAlertBytes: 100_000, MaxAlerts: 2}, newBudgets())
	for _, test := range []struct {
		body   string
		status int
	}{
		{`{"a":"` + strings.Repeat("x", 99_000) + `"}`, 200},
		{`{"a":"` + strings.Repeat("x", 100_000) + `"}`, 413},
		{`[{},{}]`, 200},
		{`[{},{},{}]`, 413},
	} {
		if resp, answer := post(t, app, "/api/incidents", []byte(test.body)); resp.StatusCode != test.status {
			t.Errorf("%.20s: status %d %.80s, want %d", test.body, resp.StatusCode, answer, test.status)
		}
	}
}

// JSON that is small on the wire but large once decoded never reaches a
// handler, whatever its content type says.
func TestJSONShapeIsCheckedBeforeAnyHandler(t *testing.T) {
	many := func(n int) string { return `{"a":[` + strings.Repeat("[],", n-1) + `[]]}` }
	deep := func(n int) string { return strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n) }
	app := newApp(Options{SNSPath: "/sns"}, newBudgets())
	handled := 0
	app.All("/*", func(c *fiber.Ctx) error { handled++; return c.SendStatus(200) })
	for _, test := range []struct {
		name, path, body string
		status           int
	}{
		{"alert values", "/api/incidents", many(maxAlertValues - 2), 200},
		{"alert values over", "/api/incidents", many(maxAlertValues - 1), 413},
		{"alert depth", "/api/incidents", deep(maxDepth), 200},
		{"alert depth over", "/api/incidents", deep(maxDepth + 1), 400},
		{"500 alerts", "/api/incidents", "[" + strings.Repeat("{},", 499) + "{}]", 200},
		{"501 alerts", "/api/incidents", "[" + strings.Repeat("{},", 500) + "{}]", 413},
		{"admin values over", "/api/admin/teams", many(maxAdminValues), 413},
		{"admin depth over", "/api/admin/teams", deep(maxDepth + 1), 400},
		{"chat depth over", "/api/v1/agent/sessions", deep(maxDepth + 1), 400},
		{"sign-in values over", "/api/auth/gateway-session", many(100), 413},
		{"sns envelope depth over", "/sns", deep(maxDepth + 1), 400},
	} {
		for _, contentType := range []string{"application/json", "text/plain", "application/xml", "multipart/form-data; boundary=x", "application/x-www-form-urlencoded"} {
			for _, body := range []string{test.body, " \n" + test.body} {
				before := handled
				resp, answer := post(t, app, test.path, []byte(body), "Content-Type", contentType)
				if resp.StatusCode != test.status || (handled > before) != (test.status == 200) {
					t.Errorf("%s as %s: status %d %.80s handled %t, want %d", test.name, contentType, resp.StatusCode, answer, handled > before, test.status)
				}
			}
		}
	}
	if resp, _ := post(t, app, "/api/auth/gateway-session", []byte(strings.Repeat("a&", maxFormFields)), "Content-Type", "application/x-www-form-urlencoded"); resp.StatusCode != 400 {
		t.Errorf("a form with too many fields answered %d, want 400", resp.StatusCode)
	}
}

func TestCompression(t *testing.T) {
	app := echoApp(Options{}, newBudgets())
	plain := `{"title":"disk full"}`
	packed := gzipBytes(t, []byte(plain))
	for _, test := range []struct {
		name      string
		body      []byte
		encodings []string
		status    int
	}{
		{"gzip", packed, []string{"gzip"}, 200},
		{"x-gzip in capitals", packed, []string{" X-GZIP "}, 200},
		{"identity then gzip", packed, []string{"identity, gzip"}, 200},
		{"a charset", []byte(plain), []string{"utf-8"}, 200},
		{"two layers", gzipBytes(t, packed), []string{"gzip, gzip"}, 415},
		{"two header lines", gzipBytes(t, packed), []string{"gzip", "gzip"}, 415},
		{"brotli", []byte("x"), []string{"br"}, 415},
		{"deflate", []byte("x"), []string{"deflate"}, 415},
		{"zstd", []byte("x"), []string{"zstd"}, 415},
		{"not gzip", []byte(plain), []string{"gzip"}, 400},
		{"cut short", packed[:len(packed)-4], []string{"gzip"}, 400},
	} {
		header := []string{}
		for _, value := range test.encodings {
			header = append(header, "Content-Encoding", value)
		}
		resp, answer := post(t, app, "/api/incidents", test.body, header...)
		if resp.StatusCode != test.status || test.status == 200 && answer != plain {
			t.Errorf("%s: %d %q, want %d", test.name, resp.StatusCode, answer, test.status)
		}
		if test.status == 415 && resp.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("%s: the answer does not name gzip", test.name)
		}
	}
}

func TestGzipIsNotUnpackedPastTheLimit(t *testing.T) {
	const (
		limit     = 1 << 20 // of an alert, packed or not
		mostBytes = 3 << 20 // the packed body as it arrives, and the limit
	)
	app := echoApp(Options{}, newBudgets())
	packed := gzipBytes(t, make([]byte, 256<<20))
	if len(packed) > limit {
		t.Fatalf("%d bytes are refused before they are unpacked", len(packed))
	}
	status, _, allocated := allocatedFor(t, app, http.MethodPost, "/api/incidents", packed)
	t.Logf("%d KiB allocated", allocated>>10)
	if status != 413 || allocated > mostBytes {
		t.Errorf("status %d with %d KiB allocated, want 413 and at most %d", status, allocated>>10, mostBytes>>10)
	}
}

func TestMultipartUploadsAreParsedAfterTheLimit(t *testing.T) {
	app := newApp(Options{SignedIn: signedInByHeader}, newBudgets())
	app.Post("/api/agent/runbooks", func(c *fiber.Ctx) error {
		form, err := c.MultipartForm()
		if err != nil {
			return c.Status(fiber.StatusBadRequest).SendString(err.Error())
		}
		return c.SendString(fmt.Sprint(form.File["files"][0].Size))
	})
	upload := func(size int) ([]byte, string) {
		var form bytes.Buffer
		mw := multipart.NewWriter(&form)
		part, _ := mw.CreateFormFile("files", "runbook.md")
		_, _ = part.Write(bytes.Repeat([]byte("x"), size))
		_ = mw.Close()
		return form.Bytes(), mw.FormDataContentType()
	}
	body, contentType := upload(3 << 20)
	if resp, answer := post(t, app, "/api/agent/runbooks", body, "Content-Type", contentType, "X-Test-Session", "yes"); resp.StatusCode != 200 || answer != fmt.Sprint(3<<20) {
		t.Errorf("a 3 MiB upload answered %d %q, want 200", resp.StatusCode, answer)
	}
	if resp, _ := post(t, app, "/api/agent/runbooks", body, "Content-Type", contentType); resp.StatusCode != 413 {
		t.Errorf("without a session it answered %d, want 413", resp.StatusCode)
	}
	body, contentType = upload(4 << 20)
	if resp, _ := post(t, app, "/api/agent/runbooks", body, "Content-Type", contentType, "X-Test-Session", "yes"); resp.StatusCode != 413 {
		t.Errorf("an upload over 4 MiB answered %d, want 413", resp.StatusCode)
	}
}

// A refused route is named with its limit and setting, once, without content.
func TestRefusalWarnsOnceWithoutContent(t *testing.T) {
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	app := echoApp(Options{MaxAlertBytes: 70_000}, newBudgets())
	if start := out.String(); strings.Count(start, "\n") != 1 || !strings.Contains(start, "ALERT_TOKENS") {
		t.Errorf("the start says %q, want one line about the missing token", start)
	}
	out.Reset()
	for range 3 {
		post(t, app, "/api/incidents", []byte(`{"a":"`+strings.Repeat("private", 11_000)+`"}`))
		post(t, app, "/api/incidents", []byte("["+strings.Repeat(`{"b":"private"},`, 600)+"{}]"))
	}
	text := out.String()
	for _, want := range []string{"alert intake", "413", "70000", "alert.max_request_bytes", "500 alerts", "alert.max_alerts_per_request"} {
		if !strings.Contains(text, want) {
			t.Errorf("the log does not name %q:\n%s", want, text)
		}
	}
	if lines := strings.Count(text, "\n"); lines != 2 || strings.Contains(text, "private") {
		t.Errorf("want 2 lines, one per reason and none with content, got %d:\n%s", lines, text)
	}
}

func TestServerTimeouts(t *testing.T) {
	app := New(Options{Routes: []Route{{Path: "/extra/login", Kind: SignIn}}})
	server := app.Server()
	if server.ReadTimeout != headerTimeout || server.IdleTimeout != idleTimeout || server.ReadBufferSize != maxHeaderBytes {
		t.Errorf("read %s idle %s header %d bytes", server.ReadTimeout, server.IdleTimeout, server.ReadBufferSize)
	}
	if server.WriteTimeout != 0 {
		t.Errorf("write timeout %s would cut long answers, want none", server.WriteTimeout)
	}
	for target, want := range map[string]string{
		"/api/incidents": "20s", "/api/auth/gateway-session": "10s", "/API/auth/gateway-session/?x=1": "10s",
		"/Extra/Login": "10s", "http://host/extra/login": "10s", "/": "20s",
	} {
		var header fasthttp.RequestHeader
		header.SetMethod(http.MethodPost)
		header.SetRequestURI(target)
		if got := server.HeaderReceived(&header).ReadTimeout; got.String() != want {
			t.Errorf("%s: the body may take %s, want %s", target, got, want)
		}
	}
}

// payloads are the largest batches the common senders send in normal use.
func payloads(t *testing.T) map[string][]byte {
	encode := func(value any) []byte {
		out, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	list := func(n int, entry func(int) any) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = entry(i)
		}
		return out
	}
	labels := func(i int) map[string]any {
		return map[string]any{"alertname": "KubePodCrashLooping", "cluster": "production-eu-west-1", "container": "checkout", "namespace": "payments",
			"pod": fmt.Sprintf("checkout-5d8c7b9f6d-%05d", i), "service": "checkout", "severity": "critical", "prometheus": "monitoring/k8s", "job": "kube-state-metrics", "uid": "1b9d6bcd-bbfd-4b2d-9b5d-ab8dfbbd4bed"}
	}
	alert := func(i int) any {
		return map[string]any{"status": "firing", "labels": labels(i), "startsAt": "2026-01-02T03:04:05.678Z", "endsAt": "0001-01-01T00:00:00Z", "fingerprint": "c4a6f0e1d2b3a495",
			"annotations":  map[string]any{"summary": "Pod is crash looping.", "description": strings.Repeat("The pod restarted many times. ", 10), "runbook_url": "https://runbooks.example.com/pod-crash-looping"},
			"generatorURL": "https://prometheus.example.com/graph?g0.expr=" + strings.Repeat("max_over_time", 12), "silenceURL": "https://grafana.example.com/alerting/silence/new?" + strings.Repeat("matcher=a%3Db&", 10),
			"values": map[string]any{"A": 12.5, "B": 1}, "valueString": "[ var='A' labels={pod=checkout} value=12.5 ]"}
	}
	group := func(n int) map[string]any {
		return map[string]any{"version": "4", "receiver": "versus", "status": "firing", "groupKey": `{}/{severity="critical"}:{alertname="KubePodCrashLooping"}`,
			"groupLabels": labels(0), "commonLabels": labels(0), "commonAnnotations": map[string]any{}, "externalURL": "https://alertmanager.example.com", "truncatedAlerts": 0, "alerts": list(n, alert)}
	}
	frame := func(i int) any {
		return map[string]any{"filename": "app/handlers/checkout.py", "abs_path": "/usr/src/app/app/handlers/checkout.py", "module": "app.handlers.checkout", "function": "charge", "lineno": i, "in_app": true,
			"context_line": "    raise PaymentError(response.text)", "pre_context": list(5, func(int) any { return "    total = sum(item.price for item in items)" }), "post_context": list(5, func(int) any { return "    return receipt" }),
			"vars": map[string]any{"items": list(10, func(i int) any { return fmt.Sprint("item-", i) }), "user": "4711", "total": 99.5}}
	}
	sentry := map[string]any{"action": "triggered", "installation": map[string]any{"uuid": "24b1f5c1"}, "data": map[string]any{"triggered_rule": "Checkout errors", "event": map[string]any{
		"event_id": "e4874d664c3540c1a32eab185f12c5ab", "platform": "python", "level": "error", "title": "PaymentError: card declined",
		"exception": map[string]any{"values": list(3, func(int) any {
			return map[string]any{"type": "PaymentError", "value": "card declined", "stacktrace": map[string]any{"frames": list(100, frame)}}
		})},
		"breadcrumbs": map[string]any{"values": list(100, func(i int) any {
			return map[string]any{"timestamp": 1.7e9, "category": "httplib", "level": "info", "data": map[string]any{"url": "https://api.example.com/v1/charge", "status_code": 200, "method": "POST"}}
		})},
		"tags": list(50, func(i int) any { return []any{fmt.Sprint("tag", i), "value"} })}}}
	// Fluent Bit sends the records of one flush as an array of flat objects.
	fluentBit := list(500, func(i int) any {
		return map[string]any{"date": 1.7e9, "stream": "stderr", "_p": "F", "log": strings.Repeat("ERROR payment failed for order 4711 with status 502; ", 12), "ServiceName": "checkout",
			"kubernetes": map[string]any{"pod_name": "checkout-5d8c7b9f6d-abcde", "namespace_name": "payments", "container_name": "checkout", "host": "ip-10-0-0-1", "labels": map[string]any{"app": "checkout", "tier": "backend"}}}
	})
	return map[string][]byte{"Alertmanager": encode(group(500)), "Grafana": encode(group(300)), "Sentry": encode(sentry), "Fluent Bit": encode(fluentBit)}
}

func TestLargestNormalPayloadsAreAccepted(t *testing.T) {
	app := newApp(Options{SNSPath: "/sns"}, newBudgets())
	app.Post("/api/incidents", echo)
	app.Post("/sns", echo)
	send := func(name, path string, body []byte) {
		t.Helper()
		t.Logf("%s: %d KiB", name, len(body)>>10)
		if resp, answer := post(t, app, path, body); resp.StatusCode != 200 || answer != string(body) {
			t.Errorf("%s with %d bytes: %d %.120s", name, len(body), resp.StatusCode, answer)
		}
		if resp, answer := post(t, app, path, gzipBytes(t, body), "Content-Encoding", "gzip"); resp.StatusCode != 200 || answer != string(body) {
			t.Errorf("%s as gzip: %d %.120s", name, resp.StatusCode, answer)
		}
	}
	for name, body := range payloads(t) {
		send(name, "/api/incidents", body)
	}
	alarm, _ := json.Marshal(map[string]any{"AlarmName": "checkout-5xx", "NewStateValue": "ALARM", "NewStateReason": "Threshold Crossed", "Trigger": map[string]any{"MetricName": "5XXError", "Dimensions": []any{map[string]any{"name": "FunctionName", "value": "checkout"}}}})
	envelope := func(message string) []byte {
		out, _ := json.Marshal(map[string]any{"Type": "Notification", "MessageId": "1", "TopicArn": "arn:aws:sns:eu-west-1:123456789012:alerts", "Message": message, "Signature": strings.Repeat("A", 344), "SignatureVersion": "1"})
		return out
	}
	send("a CloudWatch alarm over SNS", "/sns", envelope(string(alarm)))
	send("the largest SNS message", "/sns", envelope(strings.Repeat(`"`, 256<<10)))
	if err := CheckAlert(alarm); err != nil {
		t.Errorf("the alarm itself: %v", err)
	}
	if CheckAlert([]byte(strings.Repeat("[", 33))) == nil || CheckAlert([]byte("["+strings.Repeat("1,", maxAlertValues)+"1]")) == nil {
		t.Error("an alert inside a message passes without the alert limits")
	}
}
