package services

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

const fakeSecret = "Zx9fakeSecretValue77"

type failingRenderer struct{ err error }

func (r failingRenderer) Render(context.Context, core.ReportModel) (*core.ReportImage, error) {
	return nil, r.err
}

func captureLogText(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &out
}

func TestFailedDigestLogHoldsNoSecret(t *testing.T) {
	loadAgentTestConfig(t)
	previousStore, previousRenderer := Storage(), ReportRenderer()
	mem := storage.NewMemory()
	SetStorage(mem)
	t.Cleanup(func() { SetStorage(previousStore); SetReportRenderer(previousRenderer) })
	now := time.Now().UTC()
	settings := DefaultReportSettings()
	settings.Enable, settings.ScheduleEnabled = true, true
	settings.SendTime, settings.Timezone = now.Format("15:04"), "UTC"
	if err := SaveReportSettings(mem, settings); err != nil {
		t.Fatal(err)
	}
	SetReportRenderer(failingRenderer{errors.New(`Get "https://versus:` + fakeSecret + `@render.example/x?token=` + fakeSecret + `": connection refused`)})
	out := captureLogText(t)
	sendDueReport(t.Context(), mem, now, new(time.Time))
	if text := out.String(); strings.Contains(text, fakeSecret) || !strings.Contains(text, "daily digest send failed: report: render: ") || !strings.Contains(text, "connection refused") {
		t.Errorf("log = %s", text)
	}
}

// The error is cut to a length after the secret is out, so a cut can't leave a
// part of it. The result is stored with the detection.
func TestEpisodeErrorHoldsNoSecret(t *testing.T) {
	err := errors.New(strings.Repeat("x", 230) + " password=" + fakeSecret)
	out := captureLogText(t)
	logBoundedEpisodeError("record", err)
	emission := &core.DetectionEmissionResult{}
	setDetectionEmissionError(emission, err)
	for _, text := range []string{out.String(), emission.EpisodeError} {
		if strings.Contains(text, "Zx9") || !strings.Contains(text, "xxx password=[redacted]") {
			t.Errorf("text = %s", text)
		}
	}
}
