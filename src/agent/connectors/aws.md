# AWS Connector

See your AWS accounts in one place: what needs attention, what you run, how it
connects, who changed what, what Versus could not read, and what your AWS bill
is doing.

Versus only reads your accounts and never changes anything in them. Click
**Ask AI** at the top of any AWS page to ask about your accounts in plain words.

## Get started

To try it, connect one account with a read-only access key, on Docker Compose
or Helm. Start with the [AWS Quickstart](/agent/aws/quickstart).

For production, connect your accounts with a read-only IAM role instead. Next:
[AWS with an IAM role](/examples/aws-connect-role).

## Every AWS page

Open Connectors > AWS in the sidebar. Each page has the same scope bar at the
top:

| Control | What it lists |
| --- | --- |
| Accounts | Each account by name, with its account ID beside it |
| Regions | Only the Regions where this page has data, each with its place name, for example `ap-southeast-1` Singapore |

A Region you selected stays in the list, so you can switch back to all.

![The Regions list open on the Resources page: each Region code with its place name](../../docs/images/aws-resources-regions-dark.png)

When a page is missing data or could not read something, a warning icon shows
next to its title. Hover or focus the icon to see each warning and the link
that fixes it. No icon means the page has everything.

![The warning icon next to the page title, open on its list of warnings with a Details link](../../docs/images/aws-page-warnings-dark.png)

## The pages

| Page | What it answers |
| --- | --- |
| [Overview](/agent/aws/overview) | What needs attention now, across every account |
| [Topology](/agent/aws/topology) | How your accounts, groups and resources connect |
| [Resources](/agent/aws/resources) | What you run, filtered by account, Region, type, VPC and tag |
| [Coverage](/agent/aws/coverage) | What Versus could not read, and how to fix it |
| [Issues](/agent/aws/issues) | What is wrong, why, and the steps to fix it |
| [Changes](/agent/aws/changes) | Who changed what, and which change likely started an alarm |
| [FinOps](/agent/aws/finops) | Why the bill moved, who owns each part, and where you can save |

![AWS Overview with the summary card, Needs attention, Resources, the Accounts table and Changes by people](../../docs/images/aws-overview-dark.png)

## Settings

AWS > Settings lists your accounts with their status, readable services,
Regions and request rate. Admins add, recheck, reconnect or remove accounts
there, and turn on cost reads under **Advanced**.

![AWS Settings with the Accounts list, Collection cost and the Privacy card](../../docs/images/aws-settings-dark.png)

For every setting, see [AWS Configuration](/agent/aws/configuration).
