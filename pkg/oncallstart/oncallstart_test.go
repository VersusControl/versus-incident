package oncallstart

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestStartGoesOnWhenTheAWSSettingsAreBroken(t *testing.T) {
	core.SetOnCallWorkflow(nil)
	t.Cleanup(func() { core.SetOnCallWorkflow(nil) })
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(old) })

	broken := func(context.Context) (aws.Config, error) {
		return aws.Config{}, errors.New("failed to get shared config profile, prod")
	}
	start(context.Background(), config.OnCallConfig{Enable: true}, nil, broken)

	if !core.IsOnCallWorkflowInitialized() {
		t.Fatal("on-call is not set up, so an alert that pages would fail")
	}
	if err := core.GetOnCallWorkflow().Page(context.Background(), "incident", config.OnCallConfig{}); !errors.Is(err, core.ErrNoProvider) {
		t.Fatalf("a page returned %v, want the error that is shown on the incident", err)
	}
	text := logged.String()
	if strings.Count(text, "\n") != 1 || !strings.Contains(text, "nobody can be paged") || !strings.Contains(text, "profile, prod") {
		t.Fatalf("want one line with the cause, got:\n%s", text)
	}
}

func TestOnlyAWSIncidentManagerNeedsAWS(t *testing.T) {
	for provider, want := range map[string]bool{
		"": true, "aws_incident_manager": true, "pagerduty": false, "servicenow": false, "incident_io": false,
	} {
		if usesAWS(provider) != want {
			t.Errorf("usesAWS(%q) = %v", provider, !want)
		}
	}
}
