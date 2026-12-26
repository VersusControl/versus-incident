package common

import (
	"fmt"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/utils"
)

// A group of alerts from a sender that Versus has no template for shows each of
// them, in every channel, with what the group itself says and who sent it.
func TestEveryAlertOfAnUnknownGroupIsShown(t *testing.T) {
	inRepository(t)
	entry := func(name string) map[string]interface{} {
		return map[string]interface{}{"labels": map[string]interface{}{"alertname": name, "service": name + "-service"}, "annotations": map[string]interface{}{"description": name + " is down"}}
	}
	many := make([]interface{}, 1100)
	for i := range many {
		many[i] = entry(fmt.Sprintf("Part%d", i))
	}
	note := utils.EntriesNote(many)
	if note == "" {
		t.Fatal("the group is not longer than a message shows")
	}
	for _, channel := range alertChannels {
		send := func(content map[string]interface{}) string {
			sender, service := channelWith(channel, "config/"+strings.Fields(channel)[0]+"_message.tmpl")
			if _, err := sender.SendAlertWithNote(plainIncident(content)); err != nil || len(service.bodies) == 0 {
				t.Fatalf("%s: %d messages, %v", channel, len(service.bodies), err)
			}
			return shown(channel, service.bodies[0])
		}
		group := send(map[string]interface{}{"source": "shop-monitor", "message": "Look at both", "alerts": []interface{}{entry("Checkout"), entry("Payment")}})
		wanted := []string{"Checkout is down", "Payment is down", "Checkout-service", "Payment-service"}
		if channel != "email" { // the mail has a layout of its own
			wanted = append(wanted, "Look at both", "shop-monitor")
		}
		for _, want := range wanted {
			if !strings.Contains(group, want) {
				t.Errorf("%s: no %q in %.1500s", channel, want, group)
			}
		}
		if long := send(map[string]interface{}{"alerts": many}); !strings.Contains(long, note) {
			t.Errorf("%s: alerts are left out without a word: %.600s", channel, long)
		}
	}
}
