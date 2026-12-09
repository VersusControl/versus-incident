package collect

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"

	"github.com/VersusControl/versus-incident/pkg/aws/catalog"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/optin"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
)

// The account's Region opt-in status decides whether an ambiguous
// credential refusal means a Region is off. It is read with one EC2
// DescribeRegions call per account and trusted for regionStatusTTL, so the
// check costs one call per account per few hours, not one per unit run.
const (
	// regionStatusTTL is how long a read of the opt-in status is trusted.
	regionStatusTTL = 6 * time.Hour
	// regionRecheckAfter is the shortest gap between two reads: a refusal
	// in a Region the status lists as enabled reads it again (the Region
	// may have been turned off since), at most this often, and a failed
	// read is not retried sooner.
	regionRecheckAfter = 15 * time.Minute
)

// regionOptIn is this collector's attempts to read one account's opt-in
// status; the status itself lives in the shared resolver.
type regionOptIn struct {
	mu sync.Mutex
	// triedAt is when a read was last attempted.
	triedAt time.Time
	// failing is set once a failed read is logged, and cleared by the next
	// read that succeeds, so a read that keeps failing logs once.
	failing bool
}

// optInOf returns the account's opt-in record, creating it on first use.
func (collector *Collector) optInOf(account string) *regionOptIn {
	collector.optInMu.Lock()
	defer collector.optInMu.Unlock()
	if collector.optIn == nil {
		collector.optIn = make(map[string]*regionOptIn)
	}
	status, ok := collector.optIn[account]
	if !ok {
		status = &regionOptIn{}
		collector.optIn[account] = status
	}
	return status
}

// regionOff reports whether the account's opt-in status lists region as not
// opted in. The status is read only when there is no recent read: never
// read, older than regionStatusTTL, or listing region as enabled while it
// is older than regionRecheckAfter. A read the settings health check made
// counts as well as one made here. A read that fails proves nothing new:
// the last status read keeps its answer, however old, since a Region the
// account turned off is rarely turned on unnoticed, and with no status
// ever read the refusal stays a gap. A read cut short because the sync
// stopped is not an attempt, so the next sync reads again.
func (collector *Collector) regionOff(ctx context.Context, environment env, region string) bool {
	if region == model.GlobalRegion || awsauth.ValidateRegion(region) != nil {
		return false
	}
	attempts := collector.optInOf(environment.account)
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	now := collector.now()
	last, known := collector.regions.Last(environment.account)
	age := now.Sub(last.ReadAt)
	fresh := known && age < regionStatusTTL
	if fresh && (last.Off(region) || age < regionRecheckAfter) {
		return last.Off(region)
	}
	if !attempts.triedAt.IsZero() && now.Sub(attempts.triedAt) < regionRecheckAfter {
		return known && last.Off(region)
	}
	status, _, err := collector.regions.Read(ctx, environment.account, now, regionRecheckAfter, func(ctx context.Context) ([]optin.Region, error) {
		return collector.readRegionOptIn(ctx, environment, region)
	})
	if err != nil {
		if ctx.Err() == nil {
			attempts.triedAt = now
			if !attempts.failing {
				attempts.failing = true
				collector.logf("aws collect: account=%s region opt-in status not read code=%s%s; a refused call in a Region stays a gap until it is read; check that the reader policy allows ec2:DescribeRegions",
					environment.account, errorCode(err), failureCause(err))
			}
		}
		return known && last.Off(region)
	}
	attempts.triedAt, attempts.failing = now, false
	return status.Off(region)
}

// readRegionOptIn lists the opt-in status of every Region of the account:
// one DescribeRegions call, signed in the partition's always-enabled
// Region. It is metered on its own and counted in the call ledger under
// ec2 in that Region, never against the unit whose refusal asked for it,
// so the ledger shows no call in a Region that is off.
func (collector *Collector) readRegionOptIn(ctx context.Context, environment env, region string) ([]optin.Region, error) {
	home := homeRegionOf(region)
	environment.region, environment.lane, environment.regionOff = home, nil, nil
	environment.meter = newMeter(0, nil)
	defer collector.recordRead(ctx, environment.account, home, optInLedgerSource, environment.meter)
	endpoint, client, stack, err := environment.endpoint("ec2", home)
	if err != nil {
		return nil, err
	}
	output, err := ec2.NewFromConfig(environment.config(home), func(options *ec2.Options) {
		options.BaseEndpoint = &endpoint
		options.HTTPClient = client
		options.RetryMaxAttempts = 1
		options.APIOptions = append(options.APIOptions, stack...)
	}).DescribeRegions(ctx, &ec2.DescribeRegionsInput{AllRegions: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	if output == nil || len(output.Regions) == 0 {
		return nil, awsauth.ErrNetwork
	}
	regions := make([]optin.Region, 0, len(output.Regions))
	for _, entry := range output.Regions {
		regions = append(regions, optin.Region{Name: aws.ToString(entry.RegionName), Status: strings.ToLower(aws.ToString(entry.OptInStatus))})
	}
	return regions, nil
}

// optInLedgerSource is the call ledger row the opt-in read is counted in:
// the EC2 API it calls.
const optInLedgerSource = "ec2"

// homeRegionOf is the always-enabled Region of region's partition.
func homeRegionOf(region string) string {
	switch model.PartitionForRegion(region) {
	case "aws-cn":
		return "cn-north-1"
	case "aws-us-gov":
		return "us-gov-west-1"
	default:
		return catalog.GlobalHomeRegion
	}
}
