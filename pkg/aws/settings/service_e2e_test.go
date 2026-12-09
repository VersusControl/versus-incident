package settings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/probe"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

func fakeService(t *testing.T, scenario string) (*Service, *Store, *fakeaws.Server) {
	t.Helper()
	fake := fakeaws.New(t, scenario)
	store := NewStore(storage.NewMemory(), tenancy.DefaultOrgScope())
	connector := NewService(store,
		WithConfig(enabledConfig()),
		WithHTTPClient(fake.HTTPClient()),
		WithBaseProvider(staticBase),
		WithLimiter(limit.NewManager(100)),
	)
	return connector, store, fake
}

func waitForVerified(t *testing.T, connector *Service, draftID string) {
	t.Helper()
	eventually(t, "the draft to finish verifying", func() bool {
		view, err := connector.Draft("default", draftID)
		if err != nil {
			t.Fatal(err)
		}
		return view.Status == DraftVerified
	})
}

func TestNewAccountConnectEndToEnd(t *testing.T) {
	connector, _, _ := fakeService(t, "new-account-connect")
	ctx := context.Background()

	start, err := connector.CreateDraft(ctx, "default", "cloudformation")
	if err != nil {
		t.Fatal(err)
	}
	if start.DraftID == "" || start.ExternalIDMasked == "" || start.TemplateURL == "" {
		t.Fatalf("start view = %+v", start)
	}
	fullExternalID, err := connector.RevealExternalID("default", start.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(fullExternalID, ExternalIDPrefix) || strings.Contains(start.ExternalIDMasked, strings.TrimPrefix(fullExternalID, ExternalIDPrefix)) {
		t.Fatalf("external id masking failed")
	}

	probeID, err := connector.Verify("default", start.DraftID, "arn:aws:iam::444455556666:role/versus-reader")
	if err != nil {
		t.Fatal(err)
	}
	if probeID == "" {
		t.Fatal("verify returned no probe id")
	}
	waitForVerified(t, connector, start.DraftID)

	view, err := connector.Draft("default", start.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if !view.Assume.OK {
		t.Fatalf("assume failed: %+v", view.Assume)
	}
	if view.AccountID != "444455556666" {
		t.Fatalf("account id = %q", view.AccountID)
	}
	if len(view.Services) != 24 {
		t.Fatalf("services = %d", len(view.Services))
	}
	if !containsValue(view.Counts.Denied, "elasticache") {
		t.Fatalf("denied = %v", view.Counts.Denied)
	}
	if !containsValue(view.Counts.NotOnPlan, "aws-health") {
		t.Fatalf("not on plan = %v", view.Counts.NotOnPlan)
	}
	if view.Counts.NotChecked != 0 {
		t.Fatalf("not checked = %d %v", view.Counts.NotChecked, view.Counts.NotCheckedServices)
	}
	if view.FixPolicy == "" || !strings.Contains(view.FixPolicy, "elasticache:Describe*") {
		t.Fatalf("fix policy = %q", view.FixPolicy)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), fullExternalID) {
		t.Fatal("draft response revealed the full external id")
	}

	regions, err := connector.DiscoverRegions(ctx, "default", start.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if len(regions) != 4 {
		t.Fatalf("regions = %+v", regions)
	}
	found := false
	for _, region := range regions {
		if region.ResourcesFound {
			found = true
		}
	}
	if !found {
		t.Fatal("region discovery found no resources")
	}

	account, err := connector.Commit(ctx, "default", start.DraftID, "Staging", []string{"us-east-1", "eu-west-1"})
	if err != nil {
		t.Fatal(err)
	}
	if account.Source != SourceWizard || account.DisplayName != "Staging" {
		t.Fatalf("committed account = %+v", account)
	}
	if len(account.Services.Denied) != 1 || account.Services.Denied[0] != "elasticache" {
		t.Fatalf("account services = %+v", account.Services)
	}
	if account.Regions.Enabled != 2 || account.APIUse.BudgetRPS != 200 {
		t.Fatalf("account regions/api use = %+v / %+v", account.Regions, account.APIUse)
	}

	settingsView, err := connector.Connection(ctx, Principal{Org: "default", CanWrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(settingsView.Accounts) != 1 {
		t.Fatalf("settings accounts = %+v", settingsView.Accounts)
	}
	row := settingsView.Accounts[0]
	if row.AccountID != "444455556666" || row.Services.Denied[0] != "elasticache" || row.Status != StatusConnected {
		t.Fatalf("settings row = %+v", row)
	}
	if settingsView.Capabilities.Organizations {
		t.Fatal("OSS reported the Organizations capability")
	}
	if _, err := connector.Draft("default", start.DraftID); err != ErrNotFound {
		t.Fatalf("committed draft still readable: %v", err)
	}
}

func TestAssumeDeniedMapsToClosedError(t *testing.T) {
	connector, _, fake := fakeService(t, "assume-denied")
	fake.SetExternalID("vrs-ext-deliberatelydifferent")
	ctx := context.Background()
	start, err := connector.CreateDraft(ctx, "default", "cloudformation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Verify("default", start.DraftID, "arn:aws:iam::444455556666:role/versus-reader"); err != nil {
		t.Fatal(err)
	}
	waitForVerified(t, connector, start.DraftID)
	view, err := connector.Draft("default", start.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Assume.OK {
		t.Fatal("assume unexpectedly succeeded")
	}
	if view.Assume.ErrorCode != "external_id_mismatch" {
		t.Fatalf("assume error = %q", view.Assume.ErrorCode)
	}
	if view.Counts.NotChecked != 24 {
		t.Fatalf("assume failure did not report every connector as not checked: %+v", view.Counts)
	}
	if len(view.Counts.Denied) != 0 {
		t.Fatalf("assume failure produced a denial: %v", view.Counts.Denied)
	}
}

func TestThrottledProbesAreNotCheckedNeverDenied(t *testing.T) {
	connector, _, fake := fakeService(t, "throttled-api")
	fake.SetThrottle(2)
	ctx := context.Background()
	start, err := connector.CreateDraft(ctx, "default", "cloudformation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Verify("default", start.DraftID, "arn:aws:iam::111122223333:role/versus-reader"); err != nil {
		t.Fatal(err)
	}
	waitForVerified(t, connector, start.DraftID)
	view, err := connector.Draft("default", start.DraftID)
	if err != nil {
		t.Fatal(err)
	}
	if view.Counts.NotChecked == 0 {
		t.Fatalf("throttled run produced no not-checked cells: %+v", view.Counts)
	}
	if len(view.Counts.Denied) != 0 {
		t.Fatalf("throttled run produced a false denial: %v", view.Counts.Denied)
	}
	notChecked := make(map[string]bool, len(view.Counts.NotCheckedServices))
	for _, connector := range view.Counts.NotCheckedServices {
		notChecked[connector] = true
	}
	for _, row := range view.Services {
		if notChecked[row.Service] {
			if row.Status != string(probe.StatusNotChecked) || row.Items != 0 {
				t.Fatalf("throttled row = %+v", row)
			}
		}
	}
}

// The wizard's Terraform snippet must point at the module that ships in this
// repository, through a source Terraform can fetch, and pass exactly the
// inputs that module declares.
func TestTerraformSnippetUsesShippedReaderModule(t *testing.T) {
	const modulePath = "scripts/aws/terraform/versus-reader"
	snippet := terraformSnippet("arn:aws:iam::123456789012:role/versus-app", "draft-1")

	wantSource := `source               = "git::https://github.com/VersusControl/versus-incident.git//` + modulePath + `?ref=dev"`
	if !strings.Contains(snippet, wantSource) {
		t.Fatalf("snippet module source is not the shipped module:\n%s", snippet)
	}

	variables, err := os.ReadFile(filepath.Join("..", "..", "..", modulePath, "variables.tf"))
	if err != nil {
		t.Fatalf("read shipped module variables: %v", err)
	}
	declared := map[string]bool{}
	for _, match := range regexp.MustCompile(`(?m)^variable "([a-z_]+)"`).FindAllStringSubmatch(string(variables), -1) {
		declared[match[1]] = true
	}

	moduleBlock := snippet[strings.Index(snippet, `module "versus_reader" {`):]
	moduleBlock = moduleBlock[:strings.Index(moduleBlock, "\n}")]
	passed := regexp.MustCompile(`(?m)^  ([a-z_]+) += var\.([a-z_]+)$`).FindAllStringSubmatch(moduleBlock, -1)
	if len(passed) == 0 {
		t.Fatalf("snippet passes no module inputs:\n%s", snippet)
	}
	for _, input := range passed {
		if !declared[input[1]] {
			t.Errorf("snippet passes %q, which the shipped module does not declare", input[1])
		}
		if !strings.Contains(snippet, `variable "`+input[2]+`"`) {
			t.Errorf("snippet references var.%s without declaring it", input[2])
		}
	}
	for _, required := range []string{"versus_principal_arn", "external_id"} {
		if !strings.Contains(moduleBlock, "  "+required+" ") {
			t.Errorf("snippet does not pass required module input %q", required)
		}
	}
	if _, err := os.Stat(filepath.Join("..", "..", "..", modulePath, "main.tf")); err != nil {
		t.Errorf("shipped module directory is missing main.tf: %v", err)
	}
}
