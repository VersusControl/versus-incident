package common

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

// manyOf is a JSON object with n fields of the given value.
func manyOf(n int, value string) string {
	var b strings.Builder
	b.WriteString("{")
	for i := range n {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `"k%d":%s`, i, value)
	}
	return b.String() + "}"
}

func listOf(n int, value string) string {
	return "[" + strings.TrimSuffix(strings.Repeat(value+",", n), ",") + "]"
}

// An alert of 100 KB takes a bounded amount of memory in all six channels
// together, freed memory included, whatever it is made of.
func TestAnAlertOfManySmallValuesTakesBoundedMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes regular expressions allocate more; the memory limits run without it")
	}
	inRepository(t)
	shapes := map[string]string{}
	for _, value := range []string{"0", "{}", `{"labels":0}`, "[]", "null", `""`, "true", `"a"`, `{"a":1}`, `{"labels":{}}`, "[0]", `{"status":"firing"}`} {
		list := listOf(100_000/(len(value)+1), value)
		shapes["alerts "+value] = `{"receiver":"x","alerts":` + list + `}`
		shapes["dimensions "+value] = `{"AlarmName":"x","Trigger":{"Dimensions":` + list + `}}`
		shapes["dimension values "+value] = `{"AlarmName":"x","Trigger":{"Dimensions":[{"name":` + list + `,"value":` + list + `}]}}`
		shapes["one alert "+value] = `{"receiver":"x","alerts":[{"labels":{"alertname":` + list + `,"severity":` + list + `},"annotations":` + list + `}]}`
		shapes["log "+value] = `{"log":` + list + `,"level":` + list + `}`
		shapes["an agent's "+value] = `{"PatternID":"p","Source":"agent:x","Suggestions":` + list + `,"Severity":` + list + `,"Logs":` + list + `}`
		shapes["mail "+value] = `{"Logs":` + list + `,"ServiceName":` + list + `}`
		shapes["an issue's "+value] = `{"AlertKind":"kubernetes_issue","Evidence":` + list + `,"Changes":` + list + `,"Links":` + list + `}`
		wide := manyOf(100_000/(len(value)+9), value)
		shapes["fields "+value] = wide
		shapes["labels "+value] = `{"log":"x","kubernetes":{"pod_name":"p","labels":` + wide + `}}`
		shapes["alert labels "+value] = `{"receiver":"x","alerts":[{"labels":` + wide + `,"annotations":` + wide + `}]}`
	}
	shapes["deep lists"] = `{"receiver":"x","alerts":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + `,"log":` + strings.Repeat("[", 5000) + strings.Repeat("]", 5000) + `}`
	shapes["deep fields"] = `{"log":` + strings.Repeat(`{"log":`, 5000) + "0" + strings.Repeat("}", 5000) + `}`
	for _, unit := range []string{":", "&", "<", "*", "\\n", "%", "/"} {
		text := `"` + strings.Repeat(unit, 1<<20/len(unit)) + `"`
		shapes["1 MB alarm of "+unit] = `{"AlarmName":` + text + `,"AlarmArn":` + text + `}`
		shapes["1 MB agent logs of "+unit] = `{"PatternID":"p","Source":"agent:x","Logs":` + text + `}`
		shapes["1 MB summary of "+unit] = `{"PatternID":"p","Source":"agent:x","Summary":` + text + `}`
		shapes["1 MB log of "+unit] = `{"log":` + text + `}`
	}
	shapes["1,000 alerts with 48 labels"] = `{"receiver":"x","alerts":` + listOf(1000, `{"labels":`+manyOf(48, `"value"`)+`,"annotations":{"description":"d"}}`) + `}`
	forgetWarnings()
	for name, body := range shapes {
		var content map[string]interface{}
		if err := json.Unmarshal([]byte(body), &content); err != nil {
			t.Fatal(name, err)
		}
		if strings.HasPrefix(name, "an issue") {
			utils.MarkInternalAlert(content)
		}
		all := allocatedBy(func() {
			for _, channel := range alertChannels {
				if channel == "msteams connector" {
					continue
				}
				sender, service := channelWith(channel, "config/"+channel+"_message.tmpl")
				if note, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || note != "" || len(service.bodies) != 1 {
					t.Errorf("%s, %s: %d requests, note %q, %v", name, channel, len(service.bodies), note, err)
				}
			}
		})
		t.Logf("%4d MB %s", all>>20, name)
		if all > 80<<20 {
			t.Errorf("%s: the channels allocate %d MB", name, all>>20)
		}
	}
	forgetWarnings()
}

// A message says that it leaves alerts out, and how many there are.
func TestAMessageSaysHowManyAlertsThereAre(t *testing.T) {
	inRepository(t)
	const note = "This message holds 1,501 alerts, and only the first ones are shown here. Open the incident in Versus to see them all."
	for _, channel := range alertChannels {
		if channel == "email" {
			continue // its template shows no list
		}
		for n, want := range map[int]bool{1000: false, 1501: true} {
			content := map[string]interface{}{"receiver": "x", "alerts": []interface{}{nil}}
			for range n {
				content["alerts"] = append(content["alerts"].([]interface{}), map[string]interface{}{"labels": map[string]interface{}{"alertname": "Down"}})
			}
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil {
				t.Fatal(err)
			}
			if text := shown(channel, service.bodies[0]); strings.Contains(text, note) != want || !strings.Contains(text, "Down") {
				t.Errorf("%s with %d alerts: %.400s", channel, n, text)
			}
		}
	}
}

// The resource of an alarm says how many dimensions it leaves out.
func TestAnAlarmSaysHowManyDimensionsItLeavesOut(t *testing.T) {
	inRepository(t)
	for _, channel := range alertChannels {
		if channel == "email" || channel == "viber" {
			continue // their templates show no dimensions
		}
		for n, want := range map[int]bool{1000: false, 1003: true} {
			dimensions := make([]interface{}, n)
			for i := range dimensions {
				dimensions[i] = map[string]interface{}{}
			}
			dimensions[0] = map[string]interface{}{"name": "InstanceId", "value": "i-1"}
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			if _, err := sender.SendAlertWithNote(plainIncident(map[string]interface{}{"AlarmName": "a", "Trigger": map[string]interface{}{"Dimensions": dimensions}})); err != nil {
				t.Fatal(err)
			}
			if text := shown(channel, service.bodies[0]); strings.Contains(text, "InstanceId: i-1, and 3 more") != want || !strings.Contains(text, "InstanceId: i-1") {
				t.Errorf("%s with %d dimensions: %s", channel, n, text)
			}
		}
	}
}

// A template whose functions make too much still gives a message: the text up
// to there, or the short version when there is none.
func TestATemplateThatMakesTooMuchStillGivesAMessage(t *testing.T) {
	content := map[string]interface{}{"title": "Checkout is down", "text": strings.Repeat("a", 1<<20), "many": make([]int, 20000)}
	const loop = `{{ range .many }}{{ $x := upper $.text }}{{ end }}`
	for _, channel := range alertChannels {
		for body, want := range map[string]string{"{{ .title }}. Down since noon. " + loop: "Down since noon.", loop: "Checkout is down"} {
			sender, service := channelWith(channel, userTemplate(t, body))
			_, err := sender.SendAlertWithNote(plainIncident(content))
			if err != nil || len(service.bodies) != 1 {
				t.Fatalf("%s: %d requests, %v", channel, len(service.bodies), err)
			}
			if channel == "email" {
				want = utils.ShortenedIncident
			}
			if text := shown(channel, service.bodies[0]); !strings.Contains(text, want) {
				t.Errorf("%s lacks %q: %.300s", channel, want, text)
			}
		}
	}
	forgetWarnings()
	// A mail shows a long value in full.
	sender, service := channelWith("email", userTemplate(t, "{{ upper .text }}"))
	if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || strings.Count(shown("email", service.bodies[0]), "A") < 1<<20 {
		t.Errorf("the mail has %d bytes, %v", len(service.bodies[0]), err)
	}
}
