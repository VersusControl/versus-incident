package collect

import (
	"context"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// Managed prefix lists a security group lets traffic in from are read so
// the exposure rules can tell a list that holds the whole internet from one
// that does not. AWS-managed lists (S3, CloudFront origin-facing, ...) are
// only named as such: their entries are AWS's, not the customer's. Each
// customer-managed list a group of the Region refers to has its entries
// read once per run, however many groups refer to it.

// prefixListOwnerAWS is the owner DescribeManagedPrefixLists names on a
// list AWS manages.
const prefixListOwnerAWS = "AWS"

// Values of model.AttrManagedBy on a prefix list.
const (
	managedByAWS      = "aws"
	managedByCustomer = "customer"
)

// worldCIDRs are the entries that open a list to the whole internet.
var worldCIDRs = map[string]bool{"0.0.0.0/0": true, "::/0": true}

// prefixListBatch is how many list IDs one DescribeManagedPrefixLists call
// names.
const prefixListBatch = 100

// referencedPrefixLists are the prefix lists the security groups' inbound
// rules name, sorted, each once.
func referencedPrefixLists(groups []model.Resource) []string {
	seen := map[string]bool{}
	var out []string
	for _, group := range groups {
		if group.Type != "security-group" {
			continue
		}
		rules, _ := model.DecodePortRules(group.Attributes[model.AttrIngress])
		for _, rule := range rules {
			if id := rule.PrefixList; id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// prefixListRead is what readPrefixLists found: one record per list, and
// the failed calls, which the VPC unit names as gaps.
type prefixListRead struct {
	resources   []model.Resource
	describeErr error
	entryErrs   []error
}

// readPrefixLists records each referenced prefix list: who manages it and,
// for a customer-managed one, whether its entries hold 0.0.0.0/0 or ::/0
// (model.AttrOpenTo, "none" when they hold neither). A read that fails
// leaves the list marked not read with the call named, never open and
// never closed.
func (c *call) readPrefixLists(ctx context.Context, api *ec2.Client, ids []string) prefixListRead {
	return c.readPrefixListsBy(ctx, api, ids, false)
}

// readPrefixListsBy is readPrefixLists, asking by a filter on the IDs when
// byFilter is set: a list not in the answer is then gone and left out.
func (c *call) readPrefixListsBy(ctx context.Context, api *ec2.Client, ids []string, byFilter bool) prefixListRead {
	var read prefixListRead
	if len(ids) == 0 {
		return read
	}
	lists := make(map[string]*model.Resource, len(ids))
	for _, id := range ids {
		resource := c.newResource(c.ec2ARN("prefix-list", id), "prefix-list", id, "")
		resource.Attributes = map[string]string{model.AttrID: id}
		lists[id] = &resource
	}
	described := true
	seen := map[string]bool{}
	for start := 0; start < len(ids) && described; start += prefixListBatch {
		batch := ids[start:min(start+prefixListBatch, len(ids))]
		var token *string
		for {
			c.listed("DescribeManagedPrefixLists")
			input := &ec2.DescribeManagedPrefixListsInput{PrefixListIds: batch, NextToken: token}
			if byFilter {
				input = &ec2.DescribeManagedPrefixListsInput{NextToken: token, Filters: []ec2types.Filter{{Name: aws.String("prefix-list-id"), Values: batch}}}
			}
			page, err := api.DescribeManagedPrefixLists(ctx, input)
			if err != nil {
				read.describeErr = err
				described = false
				break
			}
			for _, list := range page.PrefixLists {
				resource, ok := lists[aws.ToString(list.PrefixListId)]
				if !ok {
					continue
				}
				seen[aws.ToString(list.PrefixListId)] = true
				if name := aws.ToString(list.PrefixListName); name != "" {
					resource.Name = name
				}
				resource.State = string(list.State)
				if aws.ToString(list.OwnerId) == prefixListOwnerAWS {
					resource.Attributes[model.AttrManagedBy] = managedByAWS
				} else {
					resource.Attributes[model.AttrManagedBy] = managedByCustomer
				}
			}
			if token = page.NextToken; aws.ToString(token) == "" {
				break
			}
		}
	}
	for _, id := range ids {
		resource := lists[id]
		if byFilter && described && !seen[id] {
			continue
		}
		switch {
		case !described:
			resource.Attributes[model.AttrNotRead] = "DescribeManagedPrefixLists"
		case resource.Attributes[model.AttrManagedBy] == managedByCustomer:
			if err := c.readPrefixListEntries(ctx, api, id, resource); err != nil {
				read.entryErrs = append(read.entryErrs, err)
			}
		}
		read.resources = append(read.resources, *resource)
	}
	return read
}

// readPrefixListEntries reads one customer-managed list's entries and
// keeps only which world ranges it holds.
func (c *call) readPrefixListEntries(ctx context.Context, api *ec2.Client, id string, resource *model.Resource) error {
	open := map[string]bool{}
	var token *string
	for {
		c.listed("GetManagedPrefixListEntries")
		page, err := api.GetManagedPrefixListEntries(ctx, &ec2.GetManagedPrefixListEntriesInput{PrefixListId: aws.String(id), MaxResults: aws.Int32(100), NextToken: token})
		if err != nil {
			resource.Attributes[model.AttrNotRead] = "GetManagedPrefixListEntries"
			return err
		}
		for _, entry := range page.Entries {
			if cidr := aws.ToString(entry.Cidr); worldCIDRs[cidr] {
				open[cidr] = true
			}
		}
		if token = page.NextToken; aws.ToString(token) == "" {
			break
		}
	}
	held := make([]string, 0, len(open))
	for cidr := range open {
		held = append(held, cidr)
	}
	sort.Strings(held)
	resource.Attributes[model.AttrOpenTo] = "none"
	if len(held) > 0 {
		resource.Attributes[model.AttrOpenTo] = strings.Join(held, ",")
	}
	return nil
}
