package core

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"sync"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/logging"
	"github.com/VersusControl/versus-incident/pkg/safego"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/aws/aws-sdk-go-v2/service/ssmincidents"
	"github.com/redis/go-redis/v9"
)

// OnCallProvider defines the interface for on-call notification providers
type OnCallProvider interface {
	TriggerOnCall(ctx context.Context, incidentID string, cfg *config.OnCallConfig) error
}

// Function that will be implemented in the common package to avoid circular imports
var CreateOnCallProvider func(cfg *config.Config, awsClient *ssmincidents.Client) (OnCallProvider, error)

// OnCallWorkflow pages through a single provider. The waits for an
// acknowledgement are kept with the incidents (storage.PendingDeliveryStore).
type OnCallWorkflow struct {
	provider    OnCallProvider
	redisClient redis.UniversalClient
	// sendTimeout bounds each provider call; zero means
	// config.DefaultSendTimeout.
	sendTimeout time.Duration
	// marking bounds the writes of marks that run at the same time.
	marking chan struct{}
}

const (
	// markLimit bounds one write of marks.
	markLimit = 3 * time.Second
	// markMargin is how long a mark outlives the wait.
	markMargin = 3 * time.Hour
)

var markWarnings logging.Throttle

// MarkWaiting notes in Redis that incidents wait for an acknowledgement.
// Versions up to 1.4 take one only for an incident with this mark, so during a
// rolling update it works on every replica. Nothing else reads it: without
// Redis on-call works the same. It does not wait for the write.
func (w *OnCallWorkflow) MarkWaiting(ids []string, wait time.Duration) {
	w.mark("mark incidents that wait", func(ctx context.Context) error {
		_, err := w.redisClient.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, id := range ids {
				pipe.Set(ctx, id, "pending", wait+markMargin)
			}
			return nil
		})
		return err
	})
}

// ClearWaiting removes the mark of an acknowledged incident, so a replica with
// an earlier version does not page for it either.
func (w *OnCallWorkflow) ClearWaiting(id string) {
	w.mark("clear the mark of an incident", func(ctx context.Context) error { return w.redisClient.Del(ctx, id).Err() })
}

func (w *OnCallWorkflow) mark(what string, write func(context.Context) error) {
	if w == nil || w.redisClient == nil {
		return
	}
	select {
	case w.marking <- struct{}{}:
	default:
		return
	}
	safego.Go("on-call: "+what, func() {
		defer func() { <-w.marking }()
		ctx, cancel := context.WithTimeout(context.Background(), markLimit)
		defer cancel()
		if err := write(ctx); err != nil {
			markWarnings.Fail(slog.LevelDebug, what, "redis", "on-call: could not %s in Redis: %s", what, utils.SafeErrorText(err))
		}
	})
}

// Global instance for singleton access
var (
	onCallWorkflow *OnCallWorkflow
	once           sync.Once
)

// NewOnCallWorkflow creates a new on-call workflow with the given provider
func NewOnCallWorkflow(redisClient redis.UniversalClient, provider OnCallProvider) *OnCallWorkflow {
	return &OnCallWorkflow{provider: provider, redisClient: redisClient, marking: make(chan struct{}, 8)}
}

// InitOnCallWorkflow initializes the global singleton instance
// This is called once from main.go with the Redis client and AWS client
func InitOnCallWorkflow(awsClient *ssmincidents.Client, redisClient redis.UniversalClient) {
	once.Do(func() {
		cfg := config.GetConfig()

		provider, err := CreateOnCallProvider(cfg, awsClient)
		if err != nil {
			log.Printf("on-call: nobody can be paged, because the on-call provider could not be set up; check the oncall settings: %s", utils.SafeErrorText(err))
			provider = nil // No provider
		}

		onCallWorkflow = NewOnCallWorkflow(redisClient, provider)
		onCallWorkflow.sendTimeout = cfg.Alert.SendLimit()
		log.Println("On-call workflow initialized")
	})
}

// GetOnCallWorkflow returns the global singleton instance
// This maintains compatibility with existing code
func GetOnCallWorkflow() *OnCallWorkflow {
	if onCallWorkflow == nil {
		panic("on-call workflow not initialized - call InitOnCallWorkflow first")
	}
	return onCallWorkflow
}

// IsOnCallWorkflowInitialized reports whether the global on-call workflow
// singleton has been initialized via InitOnCallWorkflow. Callers should
// check this before GetOnCallWorkflow so an uninitialized singleton is
// skipped instead of panicking the process.
func IsOnCallWorkflowInitialized() bool {
	return onCallWorkflow != nil
}

// SetOnCallWorkflow installs (or, with a nil argument, clears) the global
// on-call workflow singleton directly, bypassing the one-shot boot path in
// InitOnCallWorkflow. It lets callers wire a pre-built workflow after startup
// (or reset it) without the sync.Once guard.
func SetOnCallWorkflow(w *OnCallWorkflow) {
	onCallWorkflow = w
}

// ErrNoProvider says that nobody can be paged until a restart.
var ErrNoProvider = errors.New("Versus could not set up the on-call provider when it started. Check the on-call settings and restart it")

// HasProvider reports whether there is anything to page through.
func (w *OnCallWorkflow) HasProvider() bool { return w != nil && w.provider != nil }

// Page pages on-call for an incident now, under the send limit.
func (w *OnCallWorkflow) Page(ctx context.Context, incidentID string, oc config.OnCallConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !w.HasProvider() {
		return ErrNoProvider
	}
	limit := w.sendTimeout
	if limit <= 0 {
		limit = config.DefaultSendTimeout
	}
	// Provider errors can carry a credential in the request URL; redact
	// before the error is stored on the incident, returned or logged.
	return utils.SafeError(callWithin(ctx, limit, "the on-call provider", func(ctx context.Context) error {
		return w.provider.TriggerOnCall(ctx, incidentID, &oc)
	}))
}
