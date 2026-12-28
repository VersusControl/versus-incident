// Package oncallstart sets up on-call when a Versus process starts. Nothing
// that is down or misconfigured here stops the process, because a process that
// does not start can't send an alert at all.
package oncallstart

import (
	"context"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssmincidents"
	"github.com/redis/go-redis/v9"
)

// Start makes on-call ready. client may be nil: it only holds marks that
// replicas of version 1.4 and earlier read.
func Start(ctx context.Context, cfg config.OnCallConfig, client redis.UniversalClient) {
	start(ctx, cfg, client, func(ctx context.Context) (aws.Config, error) { return awsconfig.LoadDefaultConfig(ctx) })
}

func start(ctx context.Context, cfg config.OnCallConfig, client redis.UniversalClient, load func(context.Context) (aws.Config, error)) {
	if !usesAWS(cfg.Provider) {
		core.InitOnCallWorkflow(nil, client)
		return
	}
	settings, err := load(ctx)
	if err != nil {
		logging.Errorf("on-call: nobody can be paged, because the AWS settings could not be loaded (%s); check the AWS profile, region and credential files of Versus, then restart it. Alerts are still sent to the channels", utils.SafeErrorText(err))
		// Without a provider, each incident shows that nobody was paged.
		core.SetOnCallWorkflow(core.NewOnCallWorkflow(client, nil))
		return
	}
	core.InitOnCallWorkflow(ssmincidents.NewFromConfig(settings), client)
}

// usesAWS reports whether pages go through AWS Incident Manager, which is also
// the provider when none is named.
func usesAWS(provider string) bool { return provider == "" || provider == "aws_incident_manager" }
