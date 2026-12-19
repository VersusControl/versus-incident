# AWS Resources

See every resource Versus read in your AWS accounts, and narrow the list to the
ones you care about. Open AWS > Resources. Filter by account, Region, type, VPC
and tag, search by name or ID, and export what you see as CSV.

![AWS Resources: the filter card with Account, Region, Type, VPC and Tags, each value with its count, and the resource table with Name, ID, Type, Account, Region and Issues](../../docs/images/aws-resources-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which accounts and Regions you are looking at | Pick one account or Region, or search |
| Count | How many resources match, for example `42 of 1,310 resources` | Click **×** on a chip to drop that filter |
| Filters | Each value with how many resources it holds | Tick values to narrow the list |
| Table | One row per resource, with its open issues | Click a column header to sort |

## Filter the list

The filter card on the left has five groups: Account, Region, Type, VPC and
Tags. Each value shows how many resources it holds, so you see where your
resources are before you pick.

![The filter card with two Regions and one type ticked, the active filters as chips above the table, and the narrowed list](../../docs/images/aws-resources-filtered-dark.png)

- Tick one or more values in a group to keep only those.
- Values in different groups narrow together: ticking `eu-west-1` and Lambda
  function lists the Lambda functions in `eu-west-1`.
- Each group shows its top five values. Click **+ N more** to see the rest.
- Click **Clear all** at the top of the card to remove every filter.

The Region group lists only Regions that hold resources. A count that reads
`not read yet` belongs to an account or Region Versus has not read.

### Filter by tag

1. Type in **Search tags** under Tags to find a tag key.
2. Click the key to open its values.
3. Tick a value to keep the resources with that tag.

Versus keeps the values of the tag keys on your allowlist only. Other keys show
`Values hidden`: you can see which resources carry the key, not its value. To
change the allowlist, see [AWS Configuration](/agent/aws/configuration#security).

## Search

Type at least two characters in **Search name or ID** in the scope bar. The
list keeps the resources whose name or ID matches.

## Read the table

| Column | What it shows |
| --- | --- |
| Name | The resource's name, or No name |
| ID | The resource ID. Click the copy button to copy its ARN. |
| Type | The resource type in plain words, for example Lambda function |
| Account | The account name. Hover it to see the account ID. |
| Region | The Region code |
| Issues | Open issues on the resource, by their top severity |

Click Name, Type, Account, Region or Issues to sort. Click again to reverse the
order.

The table shows 50 resources a page. Use the Next and Previous buttons at
the bottom to move between pages.

### The Issues column

| You see | Meaning |
| --- | --- |
| A chip such as `3 Critical` | The number of open issues and the worst severity among them. Hover it for the count of each severity, then click **View all ›** to open them in Issues. |
| A dash | No open issues |
| Not read | The issues for this resource were not read |
| Not counted | The account has more open issues than Versus reads at once, so this count is unknown |

## Share or export the list

Your filters, search, sort and page are in the page address. Copy the address
to share the exact list.

Click **Export CSV** to download the list with your filters applied. The file
holds up to 10,000 resources, with these columns:

```text
name, id, type, account, account_name, region, vpc, issues_top, issues_open, issues_capped, arn
```

When more resources match, the last line of the file says how many it holds,
for example `first 10,000 of 48,210 resources`. Narrow the filters to export
the rest.

## When data is missing

When some accounts or Regions were not read in full, a warning icon shows next
to the page title. Hover or focus it to see what is missing, then click
**Details ›** to open Coverage.

## Who sees what

| Tier | What you see |
| --- | --- |
| OSS | Every connected account |
| Enterprise | Only the accounts your role may read. The filters, counts and CSV leave the other accounts out. |

## When the list is empty

| What you see | What you do |
| --- | --- |
| No resources match these filters | Click **Clear filters** |
| These filters don't work together. | Click **Clear filters** |
| Nothing on this page | The list got shorter since the link was made. Click **Back to first page**. |
| The AWS connector is off. | Turn it on in `connectors.yaml`, then restart Versus |

## See also

- [AWS Estate Overview](/agent/aws/overview)
- [AWS Topology](/agent/aws/topology)
- [AWS Issues](/agent/aws/issues)
- [AWS Coverage](/agent/aws/coverage)
