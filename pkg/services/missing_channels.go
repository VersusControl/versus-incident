package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The advice is the same for every cause, because only the log knows which it is.
const settingsAdvice = "Check in the log of Versus whether the database can't be reached or the saved secret of a channel can't be decrypted. For a secret, enter it in the UI again"

var (
	errChannelsMissing = errors.New("Some channels may be missing, because Versus could not read the channel settings that were saved in the UI. They get this alert once the settings can be read. " + settingsAdvice)
	errChannelsMissed  = errors.New("Some channels may not have got this alert, because Versus could not read the channel settings that were saved in the UI for more than an hour. " + settingsAdvice)
	errChannelUnread   = errors.New("Not sent, because Versus could not read the settings of this channel for more than an hour. " + settingsAdvice)

	errSettingsUnread = errors.New("the channel settings could not be read")
)

// channelLabels are the names of the channels in the UI.
var channelLabels = map[string]string{"slack": "Slack", "telegram": "Telegram", "viber": "Viber", "email": "Email", "msteams": "Microsoft Teams", "lark": "Lark"}

// sentByFile tells that channels got the alert in another place than the one
// that is set up in the UI.
func sentByFile(channels []string) error {
	labels := make([]string, len(channels))
	for i, channel := range channels {
		labels[i] = cmp.Or(channelLabels[channel], channel)
	}
	return fmt.Errorf("Versus sent this alert to %s as set up in the config file, because it could not read what is set up in the UI. The place that is set up in the UI did not get it", strings.Join(labels, ", "))
}

// mayMissChannels notes that the channels of the alert may not be all, because
// the channel settings could not be read. It is not done before they were. known
// is config.AlertSettingsKnown from before the channels were built.
func (d *alertDelivery) mayMissChannels(known bool, decision EmitDecision) {
	if known {
		return
	}
	d.noteFileChannels()
	if decision.Action == EmitDivert {
		if len(decision.DivertChannels) == 0 {
			return // it goes nowhere in any case
		}
		d.onlyTo = decision.DivertChannels
	}
	d.missingSince = time.Now()
}

// noteFileChannels marks the channels that look as in the config file.
func (d *alertDelivery) noteFileChannels() {
	resolved, _ := config.ResolveForAlert(context.Background(), nil)
	for i, channel := range d.channels {
		d.states[i].fromFile = isFromFile(resolved, channel)
	}
}

func isFromFile(resolved *config.Config, channel string) bool {
	return slices.Equal(channelTargets(&resolved.Alert, channel), channelTargets(&config.GetConfig().Alert, channel))
}

// park takes a channel out of its lane until its settings can be read. It uses
// neither memory nor a place there meanwhile.
func (d *alertDelivery) park(i int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if d.closed || d.states[i].done {
		return
	}
	d.states[i].parked = true
	if d.missingSince.IsZero() {
		// Its channels are known, only not their settings.
		d.missingSince, d.onlyTo = time.Now(), slices.Clone(d.channels)
	}
	// The incident says so from now on.
	safego.Go("incident: a channel without settings", func() { _ = d.recordResult() })
}

func (d *alertDelivery) missesChannels() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed && !d.missingSince.IsZero()
}

// onlyMissesChannelsLocked reports whether the alert was sent to every channel
// that is known, and waits for the others.
func (d *alertDelivery) onlyMissesChannelsLocked() bool {
	return !d.missingSince.IsZero() && !slices.ContainsFunc(d.states, func(state sendState) bool { return !state.done && !state.parked })
}

// addMissing sends the alerts that miss channels to those once the settings
// can be read. After an hour it gives up, so a setting that can never be read
// does not hold back every alert.
func (s *alertSender) addMissing() {
	var missing []*alertDelivery
	for _, d := range s.activeList() {
		d.unshelve()
		if d.missesChannels() {
			missing = append(missing, d)
		}
	}
	if len(missing) == 0 {
		return
	}
	known := config.AlertSettingsKnown()
	for _, d := range missing {
		switch {
		case known:
			d.addChannels()
		case d.missesTooLong():
			d.channelsDone()
		}
	}
}

func (d *alertDelivery) missesTooLong() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if time.Since(d.missingSince) < resumeWithin || !d.onlyMissesChannelsLocked() {
		return false
	}
	d.missingSince = time.Time{}
	parked := false
	for i := range d.states {
		if state := &d.states[i]; state.parked {
			parked, state.parked = true, false
			state.finish(errChannelUnread)
		}
	}
	if !parked {
		d.missed = errors.Join(d.missed, errChannelsMissed)
	}
	return true
}

// addChannels sends the alert to the channels it has not got yet.
func (d *alertDelivery) addChannels() {
	cfg, providers, _ := d.sender.buildChannels(d.paramsNow())
	resolved, _ := config.ResolveForAlert(context.Background(), nil)
	if !config.AlertSettingsKnown() {
		return
	}
	if d.onlyTo != nil {
		providers = filterProvidersByChannel(providers, d.onlyTo)
	}
	toQueue := d.joinChannels(cfg, resolved, providers)
	for _, i := range toQueue {
		d.queueAgain(i)
	}
	if len(toQueue) == 0 && d.channelsAreDone() {
		d.channelsDone()
	}
}

// joinChannels adds the channels that were missing and returns what to queue:
// those and the parked ones. One that waits for its turn with the settings of
// the config file gets the saved ones, and when it is too late for that the
// incident says so.
func (d *alertDelivery) joinChannels(cfg, resolved *config.Config, providers []core.AlertProvider) (toQueue []int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.countPlaceLocked()
	if !d.mayStartLocked() {
		return nil
	}
	d.missingSince = time.Time{}
	var byFile []string
	for _, provider := range providers {
		name := provider.Name()
		i := slices.Index(d.channels, name)
		if i < 0 {
			toQueue = append(toQueue, len(d.channels))
			d.addChannel(name, channelTargets(&cfg.Alert, name))
			if d.incident != nil {
				d.providers = append(d.providers, provider)
			}
			continue
		}
		state := &d.states[i]
		changed := state.fromFile && !isFromFile(resolved, name)
		state.fromFile = false
		switch _, loaded := d.loaded[i]; {
		case !changed || state.parked || state.done && state.err != nil:
		case state.done || state.running || loaded:
			byFile = append(byFile, name)
		case d.incident != nil:
			d.providers[i] = provider
		}
	}
	for i := range d.states {
		if d.states[i].parked {
			d.states[i].parked = false
			toQueue = append(toQueue, i)
		}
	}
	if len(byFile) > 0 {
		d.missed = errors.Join(d.missed, sentByFile(byFile))
	}
	return toQueue
}

// missingStateLocked is what the storage keeps of it.
func (d *alertDelivery) missingStateLocked(state *storage.DeliveryState) {
	if d.missed != nil {
		state.Missed = d.missed.Error()
	}
	if d.missingSince.IsZero() {
		return
	}
	since := d.missingSince.UTC()
	state.MissingSince, state.OnlyTo = &since, d.onlyTo
}
