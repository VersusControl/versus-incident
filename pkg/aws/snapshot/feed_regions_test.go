package snapshot

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/core"
)

// The answer's Regions are those with something to show: a change in the
// window in an account the caller may read, whatever the service, actor or
// text filters; a Region not read in full, whose changes are not known;
// and the selected Region. A Region read in full with no change is left
// out, and a caller limited to its accounts never sees a Region another
// account has not read in full.
func TestAnswerRegionsHoldChanges(t *testing.T) {
	eachBackend(t, func(t *testing.T) {
		const other = "444455556666"
		west, central, south, north, ohio := "eu-west-1", "eu-central-1", "ap-south-1", "eu-north-1", "us-east-2"
		fixture := newFeedFixture(t, []ScopeAccount{{Account: account, Name: "production", Regions: []string{west, central, north}},
			{Account: other, Name: "data", Regions: []string{south, ohio}}})
		now := fixture.clock.Now()
		change := func(id, accountID, regionName string) model.Change {
			found := feedChange(id, now.Add(-time.Hour), model.ActorPerson, "arn:aws:iam::"+accountID+":user/dave")
			found.Account, found.Region = accountID, regionName
			return found
		}
		fixture.pollSettled(account, west, change("west-1", account, west))
		fixture.pollSettled(account, central)
		fixture.pollSettled(account, model.GlobalRegion)
		fixture.pollSettled(other, south, change("south-1", other, south))
		fixture.pollSettled(other, model.GlobalRegion)
		regionsOf := func(ctx context.Context, request FeedRequest) []string {
			t.Helper()
			request.Window = 24 * time.Hour
			answer, err := fixture.feed.Answer(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			out := []string{}
			for _, entry := range answer.Regions {
				out = append(out, entry.Region)
			}
			return out
		}
		every := []string{south, north, west, ohio}
		for _, c := range []struct {
			name    string
			ctx     context.Context
			request FeedRequest
			want    []string
		}{
			{"no filter", context.Background(), FeedRequest{}, every},
			{"filters that keep no change", context.Background(), FeedRequest{Services: []string{"iam"}, Text: "nothing matches", ActorClass: string(model.ActorPipeline)}, every},
			{"a Region with no change selected", context.Background(), FeedRequest{Region: central}, []string{central}},
			{"a caller limited to one account", core.WithCallerAuthorization(context.Background(),
				core.CallerAuthorization{Authenticated: true, Accounts: &core.AccountScope{IDs: []string{account}}}), FeedRequest{}, []string{north, west}},
		} {
			if got := regionsOf(c.ctx, c.request); !slices.Equal(got, c.want) {
				t.Errorf("%s: regions = %v; want %v", c.name, got, c.want)
			}
		}
	})
}
