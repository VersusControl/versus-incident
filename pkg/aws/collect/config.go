package collect

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/configservice"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// serviceConfig reads whether the Region's AWS Config recorders are
// recording, daily and again when the change feed shows one switched.
const serviceConfig = "config"

// ConfigInterval is how often the Config recorders are read.
const ConfigInterval = 24 * time.Hour

// Config recorder states (Resource.State).
const (
	recorderRecording = "recording"
	recorderStopped   = "stopped"
	// recorderDeleted is a recorder read recording before that is gone.
	recorderDeleted = "deleted"
)

func configClient(c *call) (*configservice.Client, error) {
	endpoint, client, stack, err := c.env.endpoint("config", c.endpointRegion)
	if err != nil {
		return nil, err
	}
	return configservice.NewFromConfig(c.env.config(c.endpointRegion), func(options *configservice.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}), nil
}

// collectConfig reads each recorder's status: one record per recorder,
// recording or stopped, marked seen on once it has recorded. A recorder
// seen recording that is gone stays as deleted. A Region with no recorder
// ever seen reads "off in AWS".
func collectConfig(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := configClient(c)
	if err != nil {
		return out, err
	}
	answer, err := api.DescribeConfigurationRecorderStatus(ctx, &configservice.DescribeConfigurationRecorderStatusInput{})
	if err != nil {
		return out, err
	}
	stored := c.storedResources(ctx)
	present := map[string]bool{}
	for _, status := range answer.ConfigurationRecordersStatus {
		name := deref(status.Name)
		arn := deref(status.Arn)
		if arn == "" {
			arn = c.arn("config", "configuration-recorder/"+name)
		}
		present[arn] = true
		state := recorderStopped
		if status.Recording {
			state = recorderRecording
		}
		resource := c.newResource(arn, "configuration-recorder", name, state)
		resource.Attributes = map[string]string{model.AttrID: name}
		if seenOn(stored[arn], status.Recording) {
			resource.Attributes[model.AttrSeenOn] = "yes"
		}
		out.resources = append(out.resources, resource)
	}
	for arn, held := range stored {
		if !present[arn] && held.Type == "configuration-recorder" && held.Attributes[model.AttrSeenOn] == "yes" {
			gone := held
			gone.State = recorderDeleted
			out.resources = append(out.resources, gone)
		}
	}
	if len(out.resources) == 0 {
		out.gaps = append(out.gaps, c.offGap())
	}
	return out, nil
}
