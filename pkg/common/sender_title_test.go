package common

import (
	"regexp"
	"strings"
	"testing"
)

// The heading of a message is the title the sender gave, whatever the field is
// called. Only an alert without one is an unknown alert.
func TestAnAlertHasTheTitleOfItsSender(t *testing.T) {
	inRepository(t)
	heading := regexp.MustCompile(`(?i)(firing|resolved|unknown): ([A-Za-z ]+)`)
	for name, test := range map[string]struct {
		alert map[string]interface{}
		want  string
	}{
		"title":             {map[string]interface{}{"title": "Disk full"}, "firing: disk full"},
		"title and message": {map[string]interface{}{"title": "Disk full", "message": "No space"}, "firing: disk full"},
		"Title":             {map[string]interface{}{"Title": "Disk full"}, "firing: disk full"},
		"name":              {map[string]interface{}{"name": "Disk full"}, "firing: disk full"},
		"summary":           {map[string]interface{}{"summary": "Disk full"}, "firing: disk full"},
		"resolved":          {map[string]interface{}{"title": "Disk full", "status": "resolved"}, "resolved: disk full"},
		"none":              {map[string]interface{}{"region": "north"}, "firing: unknown alert"},
	} {
		for _, channel := range alertChannels {
			want := test.want
			if channel == "email" {
				want = strings.Replace(want, "unknown alert", "alert", 1)
			}
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			note, err := sender.SendAlertWithNote(plainIncident(test.alert))
			if err != nil || note != "" || len(service.bodies) != 1 {
				t.Fatalf("%s, %s: %d messages, note %q, %v", channel, name, len(service.bodies), note, err)
			}
			if got := strings.ToLower(strings.TrimSpace(heading.FindString(shown(channel, service.bodies[0])))); got != want {
				t.Errorf("%s, %s: the heading is %q, want %q", channel, name, got, want)
			}
		}
	}
}
