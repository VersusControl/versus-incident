# AWS Estate Overview

See the state of every AWS account on one page. Open AWS > Overview. Every
number links to the page that owns it, so you start here and go deeper from
what looks wrong.

![AWS Overview: the summary card, Needs attention with the top issues, Resources by type, the Accounts table and Changes by people](../../docs/images/aws-overview-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which accounts and Regions you are looking at | Pick one account or Region to narrow every card |
| Summary card | The numbers, each a link | Click a number to open its page |
| Needs attention | The top five open issues | Click one to open it in Issues |
| Resources | What you run, by type | Click **All resources ›** to filter the full list |
| Accounts | Each account with its resources and open issues | Click an account to see its groups in Topology |
| Changes by people | Recent changes people made to exposure or identity | Click **All changes ›** for the full list |

The Regions list shows only the Regions where you have resources. When some
data was not read, a warning icon shows next to the page title; hover it to see
what is missing.

## Summary card

| Number | What it counts | Opens |
| --- | --- | --- |
| Accounts | Accounts read in full, out of all, for example `3/4` | Coverage |
| Act now | Open issues to fix first | Issues, filtered to Act now |
| Worth a look | Open issues to check when you can | Issues, filtered to Worth a look |
| Resources | Resources Versus found | Topology |
| Grouped | The share of resources that belong to a group | Topology, at the groups level |
| Changes by people, 24 h | Changes people made in the last 24 hours | Changes |

A count Versus could not read shows `—`, never `0`. A count like `75+` means at
least 75, because some data was not read.

## Needs attention

The five most urgent open issues, each with its severity, account, Region and
when it started. Click **All issues ›** for the rest.

| Text | Meaning |
| --- | --- |
| Nothing needs attention | Every account was read, and nothing is open |
| Not assessed: no account was read | Versus has nothing to judge yet. Check Coverage. |

## Resources

The six resource types you have most of, with a count for each. The card
follows the scope bar, so pick an account or Region to see what runs there.

- Click **All resources ›** to open the Resources page with the same account
  and Region.
- Click **+ N more types** to see the types the card leaves out.

## Accounts

One row per account: its name, its role (for example Hub), its resources and
its open issues. Click the issues count to see them.

An account Versus could not read shows the reason, for example access denied.
Accounts that Versus sees links to but has not connected are counted under
Other accounts at the end of the card.

## Changes by people

Up to three recent changes people made to exposure (what is reachable from
outside) or identity (who can do what). Each line names the resource, the
account and who made it. Click **All changes ›** to open Changes.

## Find a resource

Type in **Search resources** at the right of the scope bar. Pick a result to
open it in Topology.

## When the page is empty

| What you see | What you do |
| --- | --- |
| The AWS connector is off. | Turn it on in `connectors.yaml`, then restart Versus. See [AWS Configuration](/agent/aws/configuration). |
| No AWS account is connected. | Click **Connect an account ›** |
| You don't have access to AWS Overview | Ask an owner or admin for access |

## See also

- [AWS Resources](/agent/aws/resources)
- [AWS Issues](/agent/aws/issues)
- [AWS Coverage](/agent/aws/coverage)
- [AWS Connector](/agent/connectors/aws)
