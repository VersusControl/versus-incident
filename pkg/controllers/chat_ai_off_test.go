package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/agent"
	chatagent "github.com/VersusControl/versus-incident/pkg/agent/ai/chat"
	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/gofiber/fiber/v2"
)

func answerOf(t *testing.T, app *fiber.App, method, path, body string) (int, string, string) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Gateway-Secret", configAdminSecret)
	response, err := app.Test(request, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var answer struct{ Code, Error, Message string }
	_ = json.NewDecoder(response.Body).Decode(&answer)
	return response.StatusCode, answer.Code, answer.Error + answer.Message
}

// aiOnInTheFile leaves the server as the only reason that there is no chat.
func aiOnInTheFile(t *testing.T) {
	t.Helper()
	configAdminApp(t)
	config.GetConfig().Agent.AI.Enable = true
}

type answersNothing struct{}

func (answersNothing) RunChat(context.Context, core.ChatTask) (*core.ChatTurnResult, error) {
	return nil, errors.New("no message may get this far")
}

// While AI is off a chat is refused before anything is written, with a code the
// page knows and a sentence. The chats so far stay readable.
func TestChatIsRefusedWhileAIIsOff(t *testing.T) {
	configAdminApp(t)
	provider := storage.NewMemory()
	app, _ := chatTestApp(t, provider, answersNothing{}, true)
	store, id := chatagent.NewSessionStore(provider, tenancy.DefaultOrgScope(), time.Now), createChatSession(t, app)
	agent.SetAISettingsResolver(aiOffResolver{enabled: false, ok: true})
	for _, path := range []string{
		"/api/admin/chat/sessions", "/api/admin/chat/sessions/" + id + "/messages",
		"/api/v1/agent/sessions", "/api/v1/agent/sessions/" + id + "/turns",
	} {
		status, code, text := answerOf(t, app, http.MethodPost, path, `{"message":"hello"}`)
		if status != http.StatusConflict || code != "ai_off" || !strings.HasPrefix(text, "AI is off") {
			t.Errorf("%s answered %d %q %q", path, status, code, text)
		}
	}
	if after, err := store.Get(id); err != nil || len(after.Turns) != 0 {
		t.Errorf("a refused message was stored: %+v %v", after, err)
	}
	if status, _, _ := answerOf(t, app, http.MethodGet, "/api/admin/chat/sessions/"+id, ""); status != http.StatusOK {
		t.Errorf("reading a chat answered %d", status)
	}
	agent.SetAISettingsResolver(nil)
	if status, _, _ := answerOf(t, app, http.MethodPost, "/api/admin/chat/sessions", ""); status != http.StatusCreated {
		t.Errorf("a new chat with AI on answered %d", status)
	}
}

// Without the Enterprise settings no chat is built while the file has AI off.
func TestChatSaysAIIsOffWhenTheFileHasItOff(t *testing.T) {
	aiOnInTheFile(t)
	config.GetConfig().Agent.AI.Enable = false
	SetChatServiceFactory(nil)
	app := fiber.New()
	NewChatAdminController(nil).Register(app.Group("/api"))
	if status, code, _ := answerOf(t, app, http.MethodPost, "/api/admin/chat/sessions", ""); status != http.StatusConflict || code != "ai_off" {
		t.Errorf("with AI off in the file: %d %q", status, code)
	}
	config.GetConfig().Agent.AI.Enable = true
	if status, code, _ := answerOf(t, app, http.MethodPost, "/api/admin/chat/sessions", ""); status != http.StatusServiceUnavailable || code != "chat_disabled" {
		t.Errorf("with AI on and no chat: %d %q", status, code)
	}
}

// keyUnusable is a saved "on" whose key can't be used: the switch says on, and
// AI is off.
type keyUnusable struct{ aiOffResolver }

func (keyUnusable) EffectiveAISettingsForOrg(string) (bool, string, bool) {
	return true, "claude", true
}

// The page gets what is in force, not what a switch says.
func TestAgentConfigShowsWhetherAIIsInForce(t *testing.T) {
	app := configAdminApp(t)
	ai := &config.GetConfig().Agent.AI
	for name, tc := range map[string]struct {
		file     bool
		key      string
		resolver agent.AISettingsResolver
		want     bool
	}{
		"file on":                         {true, "k", nil, true},
		"file on without a key":           {true, "", nil, false},
		"file off":                        {false, "k", nil, false},
		"file on, off in the UI":          {true, "k", aiOffResolver{enabled: false, ok: true}, false},
		"file off, on in the UI":          {false, "", aiOffResolver{enabled: true, ok: true}, true},
		"on in the UI, key can't be used": {true, "k", keyUnusable{aiOffResolver{ok: true}}, false},
	} {
		ai.Enable, ai.APIKey = tc.file, tc.key
		agent.SetAISettingsResolver(tc.resolver)
		if got := getAgentConfigAI(t, app)["enable"]; got != tc.want {
			t.Errorf("%s: the page shows AI on = %v, want %v", name, got, tc.want)
		}
	}
}

// Each edition names the place where its AI is set up.
func TestAIOffNamesTheRightPlace(t *testing.T) {
	page := configAdminApp(t)
	for name, tc := range map[string]struct {
		resolver agent.AISettingsResolver
		want     string
	}{
		"config file": {nil, "config.yaml"},
		"app":         {aiOffResolver{enabled: false, ok: true}, "Admin > AI provider"},
	} {
		agent.SetAISettingsResolver(tc.resolver)
		if got, _ := getAgentConfigAI(t, page)["how_to_turn_on"].(string); !strings.Contains(got, tc.want) {
			t.Errorf("%s: the user reads %q", name, got)
		}
	}
}

// tellsHow knows a way of its own to turn AI on.
type tellsHow struct{ aiOffResolver }

func (tellsHow) HowToTurnOnAI() string { return "AI is off here. Ask the operator." }

// savedOff is kept off by what is saved, when can is set.
type savedOff struct {
	aiOffResolver
	can bool
}

func (s savedOff) CanTurnOnAI() bool { return s.can }

// The page offers to turn AI on only while that is what is missing.
func TestPageSaysWhetherAICanBeTurnedOn(t *testing.T) {
	page := configAdminApp(t)
	for name, tc := range map[string]struct {
		resolver agent.AISettingsResolver
		want     bool
	}{
		"kept off by what is saved": {savedOff{aiOffResolver{ok: true}, true}, true},
		"off for another reason":    {savedOff{aiOffResolver{ok: true}, false}, false},
		"on":                        {savedOff{aiOffResolver{enabled: true, ok: true}, true}, false},
		"settings of their own":     {aiOffResolver{ok: true}, false},
		"no settings":               {nil, false},
	} {
		agent.SetAISettingsResolver(tc.resolver)
		if got := getAgentConfigAI(t, page)["can_turn_on"]; got != tc.want {
			t.Errorf("%s: can be turned on = %v, want %v", name, got, tc.want)
		}
	}
}

func TestPageAndChatPassOnHowToTurnOnAI(t *testing.T) {
	page := configAdminApp(t)
	chat, _ := chatTestApp(t, storage.NewMemory(), answersNothing{}, true)
	agent.SetAISettingsResolver(tellsHow{aiOffResolver{enabled: false, ok: true}})
	want := tellsHow{}.HowToTurnOnAI()
	if got := getAgentConfigAI(t, page)["how_to_turn_on"]; got != want {
		t.Errorf("the page gets %q", got)
	}
	if _, code, text := answerOf(t, chat, http.MethodPost, "/api/admin/chat/sessions", ""); code != "ai_off" || text != want {
		t.Errorf("the chat says %q (%s)", text, code)
	}
	agent.SetAISettingsResolver(tellsHow{aiOffResolver{enabled: true, ok: true}})
	if got := getAgentConfigAI(t, page)["how_to_turn_on"]; got != "" {
		t.Errorf("with AI on the page gets %q", got)
	}
}
