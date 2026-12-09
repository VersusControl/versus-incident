# AWS Topology

**See how your AWS accounts and resources connect.** Open **AWS > Topology**.
The map never draws your whole estate at once: you start with your accounts,
open one account to see its groups, and open one resource to see what it
connects to.

![AWS Topology map of the groups in one account: group cards that name the rule that made them, an Ungrouped card, and the links between them](../../docs/images/aws-topology-dark.png)

## Three levels

| Level | What you see | How you get there |
| --- | --- | --- |
| **Accounts** | Your accounts and the links between them. Accounts outside your organization sit in an **Other accounts** column. | Open **Topology**. With one account, Versus skips this level. |
| **Groups** | The groups in one account, as cards, plus **Ungrouped** and what the groups link to outside the account | Click an account, or pick one in **Accounts** |
| **Resource** | One resource in the middle, what points at it on the left, what it points at on the right | Click a resource, search for one, or follow a link from an issue |

The breadcrumb above the map, for example `Topology > Production > checkout`,
takes you back up a level.

## Groups

Versus puts each resource in the first group that fits:

1. your own corrections;
2. an app tag, a CloudFormation stack or an AppRegistry application;
3. a cluster and namespace, or an Auto Scaling group;
4. a shared name prefix;
5. the VPC.

The rest is **Ungrouped**, which is always shown. Each card says
`Made by` and the rule.

**Fix a group** (admins): click a group card to open its details, then rename
it, **Merge with** another group, or **Move a resource here**. Your change is
kept on every later read. **Corrections that no longer match** lists changes
whose resources are gone.

## Choose the links to draw

**Lens** in the scope bar sets which links the map draws. Turn on one or
more:

| Lens | Draws |
| --- | --- |
| **Network** | VPCs, subnets, security groups, routes, attachments and DNS aliases |
| **Identity** | Role trusts and what a policy allows |
| **Data and events** | Triggers, subscriptions, event targets and dead-letter queues |
| **Recent changes** | Adds the count of changes in the last 24 hours to each card |

Network, Identity and Data and events are on by default. At least one lens
stays on.

## Read cards and lines

Each card shows the service icon, the name, one line under it, and a status
dot. A card with a dashed border is something Versus can see a link to but
cannot read.

The line style says how a link is known. **Line key** under the map explains
each one:

| Line | Meaning |
| --- | --- |
| **Configured** | Stated in AWS configuration, such as a listener's target group or a DNS alias |
| **May access** | Allowed by a role trust or a resource policy. It says what is allowed, not what happens. |
| **Inferred** | Matched by a name or an address, such as a DNS name that points at a load balancer |
| **Seen from both sides** | Between accounts, read in both accounts |
| **Seen from one side** | Between accounts, read in one account only |
| **Not connected** | To an account Versus has not connected |

Hover a line, or select one of its cards, to see its words.

## Focus on one resource

Click a resource to put it in the middle. **Hops** sets how far out the map
goes, from 1 to 3. The details drawer shows:

- **Health** and **Where** it is;
- **Open issues**, with the likely cause of the top one;
- **Last change** and **Changes, 24 h**, with a link to Changes;
- **Seen from** and **Last read**.

## Label other accounts

On the accounts level, an account outside your organization shows as
**Not labelled**. Admins can click **Label this account** and give it a name,
for example `our log archive`.

## Move around the map

| To | Do |
| --- | --- |
| Pan | Drag the map |
| Zoom | Pinch, Ctrl + scroll, or **Zoom in** and **Zoom out** |
| See every card | **Fit all** |
| Find your place on a big map | **Overview map** |
| Save the map | **Download**, then **PNG image** or **SVG image** |
| Find a resource | **Search resources** in the scope bar |

## Map or list

**Map | List** in the scope bar switches to a table with the same cards:
accounts, groups or resources, with their type, open issues and the rule
that made each group. On a phone the page opens in the list.

## Large views

When a view has too many cards, the page says **Too many to draw at once**
and draws nothing, with a hint to narrow it. Pick one region, open a group,
or on a resource click **Show 1 hop** or **Show 2 hops** when the page offers it.
