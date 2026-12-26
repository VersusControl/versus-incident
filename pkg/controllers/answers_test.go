package controllers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/agent"
	"github.com/VersusControl/versus-incident/pkg/agent/ai/router"
	"github.com/VersusControl/versus-incident/pkg/redisconn"
	"github.com/VersusControl/versus-incident/pkg/teams"

	"github.com/gofiber/fiber/v2"
)

// Answers of these files go to the sender of an alert or to an on-call link,
// not to a page of the UI, and a sender needs the exact cause.
var answersForPrograms = map[string]string{
	"incident.go": "answers the program that sends alerts",
	"sns.go":      "answers Amazon SNS",
	"ack.go":      "answers the acknowledge link of an alert",
}

var (
	settingKey  = regexp.MustCompile(`\b[a-z][a-z_]*\.[a-z][a-z_]*\b`)
	codeWord    = regexp.MustCompile(`\b[A-Za-z]+_[A-Za-z_]+\b`)
	missingWord = regexp.MustCompile(`(?i)\bnot implemented\b|\byet\b|\bcoming soon\b`)
	fileName    = regexp.MustCompile(`\b[a-z]+\.(yaml|md)\b`)
)

// textFault says why a text is not for people, or returns "".
func textFault(text string) string {
	text = fileName.ReplaceAllString(text, "")
	switch {
	case settingKey.MatchString(text):
		return "names a setting key"
	case codeWord.MatchString(text):
		return "holds a code"
	case missingWord.MatchString(text):
		return "says what is missing"
	}
	return ""
}

// answerFaults finds the texts of a source file that the UI would show and a
// person could not use: a raw error, a setting key or a code.
func answerFaults(t *testing.T, name string, source any) []string {
	t.Helper()
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, name, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	var faults []string
	seen := map[token.Pos]bool{}
	report := func(node ast.Node, why string) {
		if !seen[node.Pos()] {
			seen[node.Pos()] = true
			faults = append(faults, fmt.Sprintf("%s: %s", files.Position(node.Pos()), why))
		}
	}
	rawErrors := func(root ast.Node) {
		ast.Inspect(root, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && len(call.Args) == 0 {
				if method, ok := call.Fun.(*ast.SelectorExpr); ok && method.Sel.Name == "Error" {
					report(node, "answers with a raw error")
				}
			}
			return true
		})
	}
	shown := func(root ast.Expr) {
		rawErrors(root)
		ast.Inspect(root, func(node ast.Node) bool {
			if literal, ok := node.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				text, _ := strconv.Unquote(literal.Value)
				if why := textFault(text); why != "" {
					report(node, fmt.Sprintf("%s: %q", why, text))
				}
			}
			return true
		})
	}
	ast.Inspect(file, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			if method, ok := node.Fun.(*ast.SelectorExpr); ok && (method.Sel.Name == "JSON" || method.Sel.Name == "SendString") {
				for _, argument := range node.Args {
					rawErrors(argument)
				}
			}
		case *ast.CompositeLit:
			if kind, ok := node.Type.(*ast.Ident); ok && kind.Name == "refusal" && len(node.Elts) == 3 {
				shown(node.Elts[2])
			}
		case *ast.KeyValueExpr:
			key := ""
			switch k := node.Key.(type) {
			case *ast.Ident:
				key = k.Name
			case *ast.BasicLit:
				key, _ = strconv.Unquote(k.Value)
			}
			switch strings.ToLower(key) {
			case "error", "message", "reason", "action":
				shown(node.Value)
			}
		case *ast.AssignStmt:
			for i, target := range node.Lhs {
				if field, ok := target.(*ast.SelectorExpr); ok && field.Sel.Name == "Error" && i < len(node.Rhs) {
					shown(node.Rhs[i])
				}
			}
		}
		return true
	})
	return faults
}

func TestAnswersAreWrittenForPeople(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || answersForPrograms[name] != "" {
			continue
		}
		for _, fault := range answerFaults(t, name, nil) {
			t.Errorf("%s; write what happened and what to do, and log the cause", fault)
		}
	}
}

func TestAnswerCheckFindsFaults(t *testing.T) {
	for name, statement := range map[string]string{
		"raw error in a body":   `c.JSON(fiber.Map{"error": err.Error()})`,
		"raw error in a list":   `c.JSON([]string{err.Error()})`,
		"raw error as text":     `c.SendString("failed: " + err.Error())`,
		"raw error in a field":  `record.Error = runErr.Error()`,
		"setting key":           `c.JSON(fiber.Map{"error": "Set agent.enable to true."})`,
		"code in a refusal":     `refusal{400, "x", "Send window_seconds."}.send(c)`,
		"what does not exist":   `refusal{501, "x", "This is not implemented."}.send(c)`,
		"code in a typed error": `c.JSON(agentapi.Error{Code: "a_b", Message: "bad a_b"})`,
	} {
		if faults := answerFaults(t, "x.go", "package x\nfunc f() { "+statement+" }"); len(faults) != 1 {
			t.Errorf("%s: faults = %v, want one", name, faults)
		}
	}
	good := `package x
func f() { refusal{503, "agent_disabled", "Add a cluster in connectors.yaml, then restart Versus."}.send(c) }`
	if faults := answerFaults(t, "x.go", good); len(faults) != 0 {
		t.Errorf("a sentence was refused: %v", faults)
	}
}

func TestFailureKeepsTheCauseOutOfTheAnswer(t *testing.T) {
	cause := errors.New("dial tcp 10.0.0.9:5432: refused")
	app := fiber.New()
	app.Get("/failed", func(c *fiber.Ctx) error { return answerInternal.sendFailure(c, "test the answer", cause) })
	app.Get("/redis", func(c *fiber.Ctx) error {
		return clearPatternsFailure(fmt.Errorf("reset: %w", redisconn.ErrUnavailable)).send(c)
	})
	app.Get("/team", func(c *fiber.Ctx) error { return mapStoreErr(c, teams.ErrUnknownMember) })
	app.Get("/name", func(c *fiber.Ctx) error { return mapStoreErr(c, teams.ErrInvalid) })
	app.Get("/rule", func(c *fiber.Ctx) error { return overrideRefusal(agent.ErrOverrideLimit).send(c) })
	for path, want := range map[string]struct {
		status int
		code   string
	}{
		"/failed": {500, "internal_error"},
		"/redis":  {500, "redis_unavailable"},
		"/team":   {400, "member_not_found"},
		"/name":   {400, "name_required"},
		"/rule":   {400, "too_many_rules"},
	} {
		response, err := app.Test(httptest.NewRequest("GET", path, nil), -1)
		if err != nil {
			t.Fatal(err)
		}
		var body struct{ Error, Code string }
		err = json.NewDecoder(response.Body).Decode(&body)
		response.Body.Close()
		if err != nil || response.StatusCode != want.status || body.Code != want.code || body.Error == "" {
			t.Errorf("%s: status %d, body %+v, err %v", path, response.StatusCode, body, err)
		}
		if strings.Contains(body.Error, "10.0.0.9") {
			t.Errorf("%s: the answer shows the cause: %q", path, body.Error)
		}
	}
}

func TestAgentOffAnswersWithACode(t *testing.T) {
	app := fiber.New()
	app.Post("/services", (&AgentController{}).createService)
	request := httptest.NewRequest("POST", "/services", bytes.NewReader([]byte(`{"name":"checkout"}`)))
	request.Header.Set("Content-Type", "application/json")
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var body struct{ Error, Code string }
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 503 || body.Code != "agent_disabled" || body.Error != answerAgentOff.text {
		t.Errorf("status %d, body %+v", response.StatusCode, body)
	}
}

func TestAnalysisFailureNamesTheHourlyLimit(t *testing.T) {
	if got := analysisFailure(fmt.Errorf("analyze: %w", router.ErrRateLimited)); !strings.Contains(got, "this hour") {
		t.Errorf("text = %q", got)
	}
	if got := analysisFailure(errors.New("secret detail")); strings.Contains(got, "secret detail") {
		t.Errorf("text shows the cause: %q", got)
	}
}
