# AWS Topology

See how your AWS accounts and resources connect. Open AWS > Topology. You start
with your accounts, open one account to see its groups, and open one resource
to see what it connects to.

![AWS Topology map of the groups in one account: group cards that name the rule that made them, an Ungrouped card, and the links between them](../../docs/images/aws-topology-dark.png)

## Three levels

| Level | What you see | How you get there |
| --- | --- | --- |
| Accounts | Your accounts and the links between them. Accounts outside your organization sit in an Other accounts column. | Open Topology. With one account, Versus skips this level. |
| Groups | The groups in one account, as cards, plus Ungrouped and what the groups link to outside the account | Click an account, or pick one in Accounts |
| Resource | One resource in the middle, what points at it on the left, what it points at on the right | Click a resource, search for one, or follow a link from an issue |

The breadcrumb above the map, for example `Topology > Production > checkout`,
takes you back up a level.

The Regions list shows only the Regions where you have resources. When some
data was not read, a warning icon shows next to the page title; hover it to see
what is missing.

## Groups

Versus puts each resource in the first group that fits:

1. your own corrections;
2. an app tag, a CloudFormation stack or an AppRegistry application;
3. a cluster and namespace, or an Auto Scaling group;
4. a shared name prefix;
5. the VPC.

The rest is Ungrouped, which is always shown. Each card says `Made by` and the
rule.

Admins can fix a group. Click a group card to open its details, then:

- rename the group;
- click **Merge with** to join it to another group;
- click **Move a resource here** to add a resource to it.

Your change is kept on every later read.

## Choose the links to draw

Open **Lens** in the scope bar and turn on one or more:

| Lens | Draws |
| --- | --- |
| Network | VPCs, subnets, security groups, routes, attachments and DNS aliases |
| Identity | Role trusts and what a policy allows |
| Data and events | Triggers, subscriptions, event targets and dead-letter queues |
| Recent changes | Adds the count of changes in the last 24 hours to each card |

Network, Identity and Data and events are on by default. At least one lens
stays on.

## Read cards and lines

Each card shows the service icon, the name, one line under it, and a status
dot. A card with a dashed border is something Versus can see a link to but
cannot read.

The line style says how a link is known. The line key under the map explains
each one:

| Line | Meaning |
| --- | --- |
| Configured | Stated in AWS configuration, such as a listener's target group or a DNS alias |
| May access | Allowed by a role trust or a resource policy. It says what is allowed, not what happens. |
| Inferred | Matched by a name or an address, such as a DNS name that points at a load balancer |
| Seen from both sides | Between accounts, read in both accounts |
| Seen from one side | Between accounts, read in one account only |
| Not connected | To an account Versus has not connected |

Hover a line, or select one of its cards, to see its words.

## Focus on one resource

Click a resource to put it in the middle. **Hops** sets how far out the map
goes, from 1 to 3. The details drawer shows:

- its health and where it is;
- its open issues, with the likely cause of the top one;
- its last change and the changes in the last 24 hours, with a link to Changes;
- who sees it and when it was last read.

## Label other accounts

On the accounts level, an account outside your organization shows as
Not labelled. Admins can click **Label this account** and give it a name, for
example `our log archive`.

## Move around the map

| To | Do |
| --- | --- |
| Pan | Drag the map |
| Zoom | Pinch, Ctrl + scroll, or the zoom buttons |
| See every card | Click **Fit all** |
| Find your place on a big map | Click **Overview map** |
| Save the map | Click **Download**, then PNG image or SVG image |
| Find a resource | Type in **Search resources** in the scope bar |

## Map or list

Switch **Map | List** in the scope bar to see the same cards as a table, with
their type, open issues and the rule that made each group. To filter every
resource by type, VPC or tag, use [AWS Resources](/agent/aws/resources).

## Large views

When a view has too many cards, the page says Too many to draw at once and
draws nothing. Pick one Region, or open a group. On a resource, pick fewer hops
when the page offers them.

## See also

- [AWS Estate Overview](/agent/aws/overview)
- [AWS Issues](/agent/aws/issues)
- [AWS Changes](/agent/aws/changes)
- [AWS Connector](/agent/connectors/aws)
