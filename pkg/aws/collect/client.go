package collect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
)

// maxPageBytes bounds one collector response. Collectors ask for full pages,
// so the cap is wider than a probe's, but still finite.
const maxPageBytes = 16 * 1024 * 1024

// Closed error codes a unit failure records. They extend the awsauth
// vocabulary with the two probe outcomes a collector can also meet.
const (
	CodeDenied    = "denied"
	CodeNotOnPlan = "not_on_plan"
	CodeInvalid   = "invalid_snapshot"
	CodeStorage   = "storage"
	// CodeNotInRegion: the service has no endpoint in the region (its host
	// does not resolve, or AWS answers that the region is unsupported).
	CodeNotInRegion   = "not_available_in_region"
	codeThrottledWord = "throttled"
)

// codeUnrecognizedClient is UnrecognizedClientException, AuthFailure or
// InvalidClientTokenId before the account's health resolves it
// (env.resolve). It is never recorded as is.
const codeUnrecognizedClient = "unrecognized_client"

// CodeCredentialsRefused is a call AWS refused for its credentials while
// the account's own identity check passes: the read is a gap with that
// cause. It is never read as a Region that is off.
const CodeCredentialsRefused = "credentials_invalid"

// AccountHealth is what the account's identity check last said.
type AccountHealth int

const (
	// AccountHealthUnknown: no identity check has finished yet.
	AccountHealthUnknown AccountHealth = iota
	// AccountHealthHealthy: the account's credentials sign in.
	AccountHealthHealthy
	// AccountHealthFailing: the account's identity check is failing.
	AccountHealthFailing
)

// resolve names an ambiguous credential refusal. With the account's
// identity check failing it is the account's credential failure. AWS gives
// the same answer in a Region that is not enabled and for a token it does
// not accept in an enabled one, so only a positive signal says a Region is
// off: the account's opt-in status listing the Region as not opted in
// (regionOff), or an explicit opt-in or Region-disabled error. Anything
// else is a refused call, a real gap.
func (environment env) resolve(code string) string {
	if code != codeUnrecognizedClient {
		return code
	}
	if environment.identity == AccountHealthFailing {
		return awsauth.ErrNoServerIdentity.Error()
	}
	if environment.regionOff != nil && environment.regionOff() {
		return awsauth.ErrRegionDisabled.Error()
	}
	return CodeCredentialsRefused
}

// errLocalBackoff is returned when the shared limiter is pausing this account
// and region after a throttling reply. It is reported as throttled.
var errLocalBackoff = errors.New("throttled")

// regionalHosts maps a client to the DNS label of its regional endpoint.
var regionalHosts = map[string]string{
	"acm":             "acm",
	"access-analyzer": "access-analyzer",
	"guardduty":       "guardduty",
	"inspector2":      "inspector2",
	"securityhub":     "securityhub",
	"apigateway":      "apigateway",
	"appregistry":     "servicecatalog-appregistry",
	"autoscaling":     "autoscaling",
	"cloudformation":  "cloudformation",
	"cloudtrail":      "cloudtrail",
	"cloudwatch":      "monitoring",
	"config":          "config",
	"dynamodb":        "dynamodb",
	"ec2":             "ec2",
	"ecs":             "ecs",
	"eks":             "eks",
	"elasticache":     "elasticache",
	"ecr":             "api.ecr",
	"elbv2":           "elasticloadbalancing",
	"events":          "events",
	"kinesis":         "kinesis",
	"kms":             "kms",
	"lambda":          "lambda",
	"ram":             "ram",
	"rds":             "rds",
	"s3":              "s3",
	"s3control":       "s3-control",
	"sfn":             "states",
	"sns":             "sns",
	"servicequotas":   "servicequotas",
	"sqs":             "sqs",
	"sts":             "sts",
	"tagging":         "tagging",
}

// globalHosts maps a client to its single global endpoint.
var globalHosts = map[string]string{
	"cloudfront": "cloudfront.amazonaws.com",
	"health":     "health.us-east-1.amazonaws.com",
	"iam":        "iam.amazonaws.com",
	// Organizations has one endpoint, in us-east-1.
	"organizations": "organizations.us-east-1.amazonaws.com",
	"route53":       "route53.amazonaws.com",
	"s3-global":     "s3.amazonaws.com",
}

// env carries one account's credentials, transport and shared limiter into a
// unit. Region is the limiter region: the unit's region, or us-east-1 for a
// global service.
type env struct {
	account     string
	region      string
	credentials aws.CredentialsProvider
	httpClient  aws.HTTPClient
	limiter     *limit.Manager
	// lane, when set, is the API's own limiter: its rate cap and its
	// throttling pauses apply, and the shared limiter only meters the
	// account's budget, so a throttle on this API pauses only this API.
	lane    *limit.Manager
	retries int
	// identity is the account's health when the sync started.
	identity AccountHealth
	// meter counts the unit run's requests and enforces its budget; nil
	// counts nothing.
	meter *meter
	sleep func(context.Context, time.Duration) error
	// deadline bounds one AWS call, from the request to the read answer;
	// nil gives every call callTimeout. Waits on the limiter are outside
	// it.
	deadline func(context.Context) (context.Context, context.CancelFunc)
	// regionOff reports whether the account's opt-in status lists the
	// unit's Region as not enabled; nil never proves it.
	regionOff func() bool
}

// callTimeout bounds one AWS call. A call that has not answered by then
// fails with timeout, so one stalled connection cannot hold its unit, and
// the unit retries on its next run.
const callTimeout = 30 * time.Second

// callContext is the context one AWS call runs under.
func (environment env) callContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if environment.deadline != nil {
		return environment.deadline(ctx)
	}
	return context.WithTimeout(ctx, callTimeout)
}

// host returns the exact host a client may reach in endpointRegion.
func host(client, endpointRegion string) (string, bool) {
	if fixed, ok := globalHosts[client]; ok {
		return fixed, true
	}
	prefix, ok := regionalHosts[client]
	if !ok || awsauth.ValidateRegion(endpointRegion) != nil {
		return "", false
	}
	suffix := "amazonaws.com"
	if strings.HasPrefix(endpointRegion, "cn-") {
		suffix = "amazonaws.com.cn"
	}
	return prefix + "." + endpointRegion + "." + suffix, true
}

// config builds an SDK configuration without loading ambient providers.
func (environment env) config(signingRegion string) aws.Config {
	return aws.Config{
		Region:           signingRegion,
		Credentials:      awsauth.MarkCredentialFailures(environment.credentials),
		HTTPClient:       environment.httpClient,
		RetryMaxAttempts: 1,
	}
}

// endpoint pins a client to its exact host over TLS and returns the base
// endpoint, the pinned transport and the limiter middleware.
func (environment env) endpoint(client, endpointRegion string) (string, aws.HTTPClient, []func(*middleware.Stack) error, error) {
	exact, ok := host(client, endpointRegion)
	if !ok {
		return "", nil, nil, awsauth.ErrNetwork
	}
	pinned := pinnedHTTPClient{client: environment.httpClient, host: exact}
	return "https://" + exact, pinned, []func(*middleware.Stack) error{environment.limitStack}, nil
}

// limitStack installs the shared limiter around every operation call so no
// AWS request, including a retry, can bypass the per-account, per-region
// budget or the API-use meter.
func (environment env) limitStack(stack *middleware.Stack) error {
	return stack.Initialize.Add(limitMiddleware{environment: environment}, middleware.Before)
}

type limitMiddleware struct {
	environment env
}

func (limitMiddleware) ID() string { return "VersusSharedLimiter" }

func (handler limitMiddleware) HandleInitialize(ctx context.Context, input middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
	environment := handler.environment
	attempts := environment.retries + 1
	if attempts < 1 {
		attempts = 1
	}
	var (
		output   middleware.InitializeOutput
		metadata middleware.Metadata
		err      error
	)
	pauser := environment.limiter
	if environment.lane != nil {
		pauser = environment.lane
	}
	if pauser == nil {
		for attempt := 0; attempt < attempts; attempt++ {
			if err := environment.meter.take(ctx); err != nil {
				return output, metadata, err
			}
			callCtx, cancel := environment.callContext(ctx)
			output, metadata, err = next.HandleInitialize(callCtx, input)
			cancel()
			if err == nil || !isThrottle(err) || attempt+1 == attempts || environment.pause(ctx, 2*time.Second) != nil {
				return output, metadata, err
			}
		}
		return output, metadata, err
	}
	// The call adapts with every other call of the account and Region
	// (limit.Call): a pause another call's throttle set is waited out, and
	// only a throttle on a request that ran alone uses up a retry, so our
	// own concurrency never runs a call out of retries. The waits and the
	// sends are still bounded, so a pass in which AWS throttles everything
	// ends.
	call := pauser.Start(environment.account, environment.region)
	defer call.End()
	counted, waits, sends := 0, 0, 0
	var waited time.Duration
	for {
		if waitErr := call.Wait(ctx); waitErr != nil {
			if !errors.Is(waitErr, limit.ErrBackoff) {
				return output, metadata, waitErr
			}
			if err == nil {
				err = errLocalBackoff
			}
			// Other calls' throttles may pause the account and Region many
			// times while this call waits its turn: it waits them out up to
			// maxPausedWait in all.
			pause := pauser.Paused(environment.account, environment.region)
			waits++
			waited += pause
			if waited > maxPausedWait || waits > maxPauseWaitCount || environment.pause(ctx, pause) != nil {
				return output, metadata, err
			}
			continue
		}
		if environment.lane != nil && environment.limiter != nil {
			if waitErr := environment.limiter.WaitBudget(ctx, environment.account, environment.region); waitErr != nil {
				call.Abandon()
				return output, metadata, waitErr
			}
		}
		if err := environment.meter.take(ctx); err != nil {
			call.Abandon()
			return output, metadata, err
		}
		callCtx, cancel := environment.callContext(ctx)
		output, metadata, err = next.HandleInitialize(callCtx, input)
		cancel()
		sends++
		if err == nil || !isThrottle(err) {
			if answeredByAWS(err) {
				call.Answered()
			} else {
				// A timeout, a cancel or a network failure says nothing
				// about throttling: the pause and the recovery stay.
				call.Abandon()
			}
			return output, metadata, err
		}
		pause, counts := call.Throttled()
		if counts {
			counted++
		}
		if counted >= attempts || sends >= maxPauseWaits*attempts || environment.pause(ctx, pause) != nil {
			return output, metadata, err
		}
	}
}

// answeredByAWS reports whether a call that was not throttled got an
// answer from AWS: success, or an error AWS replied with. A call that ran
// out of time, was cancelled or never reached AWS did not.
func answeredByAWS(err error) bool {
	if err == nil {
		return true
	}
	var apiError smithy.APIError
	var response *smithyhttp.ResponseError
	var awsResponse *awshttp.ResponseError
	return errors.As(err, &apiError) || errors.As(err, &response) || errors.As(err, &awsResponse)
}

// maxPauseWaits bounds, per allowed attempt, how many requests one call
// sends in all, counting throttles that met our own other requests.
const maxPauseWaits = 4

// maxPausedWait bounds how long one call waits out pauses other calls'
// throttles set, and maxPauseWaitCount how many it waits out, so a pass in
// which AWS throttles everything ends.
const (
	maxPausedWait     = 2 * time.Minute
	maxPauseWaitCount = 100
)

func (environment env) pause(ctx context.Context, duration time.Duration) error {
	if environment.sleep != nil {
		return environment.sleep(ctx, duration)
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// awsCode is an AWS error code in the spelling the collector matches,
// whatever case AWS answered it in.
func awsCode(code string) string { return awsauth.KnownCode(code) }

func isThrottle(err error) bool {
	if errors.Is(err, errLocalBackoff) {
		return true
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		switch awsCode(apiError.ErrorCode()) {
		case "Throttling", "ThrottlingException", "RequestLimitExceeded", "TooManyRequestsException",
			"SlowDown", "RequestThrottled", "RequestThrottledException", "PriorRequestNotComplete":
			return true
		}
	}
	return false
}

// errorCode maps a failure onto the closed vocabulary. Provider text is read
// only to tell an expired token from a disabled region, and is never kept or
// returned.
func errorCode(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errCallBudget) {
		return CodeCapped
	}
	if isThrottle(err) {
		return codeThrottledWord
	}
	// A call that ran out of time, even while its signer was still loading
	// credentials, is a timeout, not a credential failure.
	if errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, awsauth.ErrNoServerIdentity) {
		return awsauth.ErrTimeout.Error()
	}
	if credentialsRejected(err) {
		return awsauth.ErrNoServerIdentity.Error()
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		switch awsCode(apiError.ErrorCode()) {
		case "AccessDenied", "AccessDeniedException", "UnauthorizedOperation", "AuthorizationError",
			"AuthorizationErrorException", "NotAuthorized", "Forbidden", "MissingAuthenticationTokenException",
			"UnauthorizedException":
			return CodeDenied
		case "SubscriptionRequiredException":
			return CodeNotOnPlan
		case "OptInRequired", "RegionDisabledException", "RegionDisabled":
			return awsauth.ErrRegionDisabled.Error()
		case "UnrecognizedClientException", "AuthFailure", "InvalidClientTokenId":
			// AWS answers these for a key or token it does not accept, in
			// any Region, including one that is not enabled (JSON, EC2 and
			// query or XML services respectively); the account's health
			// names the cause (env.resolve). They alone never prove that a
			// Region is off.
			return codeUnrecognizedClient
		case "RequestTimeout", "RequestTimeoutException":
			return awsauth.ErrTimeout.Error()
		}
		// Every AccessDenied variant (AccessDeniedFault, an organization's
		// AccessDeniedForDependencyException) is a denial, never a feature
		// that is off.
		if strings.HasPrefix(strings.ToLower(apiError.ErrorCode()), "accessdenied") {
			return CodeDenied
		}
	}
	if awsauth.ServiceNotInRegion(err) {
		return CodeNotInRegion
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return awsauth.ErrTimeout.Error()
	}
	if code := awsauth.ErrorCode(err); code != "" {
		return code
	}
	return awsauth.ErrNetwork.Error()
}

// failureCause names a failed call for the log: the SDK's service and
// operation, and the error code AWS answered with, as " call=EC2.DescribeVpcs
// aws_code=AuthFailure". The provider's message is never included, and a
// code that is not a plain identifier is left out.
func failureCause(err error) string {
	var out strings.Builder
	var operation *smithy.OperationError
	if errors.As(err, &operation) {
		service := strings.ReplaceAll(operation.ServiceID, " ", "")
		if plainIdentifier(service) && plainIdentifier(operation.OperationName) {
			out.WriteString(" call=")
			out.WriteString(service)
			out.WriteString(".")
			out.WriteString(operation.OperationName)
		}
	}
	if code := apiErrorCode(err); plainIdentifier(code) {
		out.WriteString(" aws_code=")
		out.WriteString(code)
	}
	return out.String()
}

// plainIdentifier reports a short run of letters, digits, dots and
// underscores.
func plainIdentifier(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_':
		default:
			return false
		}
	}
	return true
}

// credentialsRejected reports a failure of the server's credentials rather
// than of a permission or a region: AWS rejected an expired, revoked or
// malformed token or key, or the signer could not load credentials at all.
// It reads as no_server_identity, the code the health check gives the same
// condition. An unrecognised token is ambiguous (AWS answers it for a
// disabled opt-in region too), so only an explicitly expired one counts;
// InvalidClientTokenId always names the key itself.
func credentialsRejected(err error) bool {
	var signing *v4.SigningError
	if errors.As(err, &signing) || errors.Is(err, awsauth.ErrNoServerIdentity) {
		return true
	}
	var apiError smithy.APIError
	if !errors.As(err, &apiError) {
		return false
	}
	switch awsCode(apiError.ErrorCode()) {
	case "ExpiredToken", "ExpiredTokenException", "InvalidAccessKeyId", "SignatureDoesNotMatch", "MissingAuthenticationToken",
		// EC2 and the services on its API answer an expired session token
		// with RequestExpired.
		"RequestExpired":
		return true
	case "UnrecognizedClientException", "AuthFailure", "InvalidClientTokenId":
		return strings.Contains(strings.ToLower(apiError.ErrorMessage()), "expired")
	}
	return false
}

// notSetCodes are the answers AWS gives when a setting simply is not set:
// no bucket policy, no public access block, no tag set, no such role, no
// repository policy, a credential report not generated yet, no
// organization. Each is a read
// that succeeded and found nothing, never a gap and never a denial.
var notSetCodes = map[string]bool{
	"NoSuchBucketPolicy":                   true,
	"NoSuchPublicAccessBlockConfiguration": true,
	"NoSuchTagSet":                         true,
	"NoSuchWebsiteConfiguration":           true,
	"NoSuchEntity":                         true,
	"RepositoryPolicyNotFoundException":    true,
	"ReportNotPresent":                     true,
	// The account is in no organization.
	"AWSOrganizationsNotInUseException": true,
}

// notSetAnswer reports whether err is AWS saying a setting is not set.
func notSetAnswer(err error) bool { return err != nil && notSetCodes[apiErrorCode(err)] }

// apiErrorCode returns the provider error code without its message, for the
// few "not configured" answers that are data rather than failures.
func apiErrorCode(err error) string {
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		return awsCode(apiError.ErrorCode())
	}
	return ""
}

// pinnedHTTPClient rejects any request that leaves the expected host and caps
// the response body.
type pinnedHTTPClient struct {
	client aws.HTTPClient
	host   string
}

func (pinned pinnedHTTPClient) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host != pinned.host {
		return nil, awsauth.ErrNetwork
	}
	response, err := pinned.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.ContentLength > maxPageBytes {
		response.Body.Close()
		return nil, awsauth.ErrNetwork
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxPageBytes+1))
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > maxPageBytes {
		return nil, awsauth.ErrNetwork
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	return response, nil
}
