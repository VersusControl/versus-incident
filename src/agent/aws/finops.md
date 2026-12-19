# AWS FinOps

See why your AWS bill went up, who owns each part, and where you can save. Open
AWS > FinOps. The page reads Cost Explorer once a day and never changes AWS.
Every saving is a guide you follow yourself.

![AWS FinOps page: the cost, change and forecast cards, What moved the cost with one row per driver, and the Spend by service, Spend by and Savings found tables below](../../docs/images/aws-finops-overview-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which period, comparison, accounts, Regions and teams you are looking at | Narrow to the account or team you care about |
| Warning icon | Shown next to the title only when some cost is missing or skipped | Hover it to see what is missing and how to fix it |
| Three cards | The cost, the change and the month-end forecast | Check the change word: Up, Down or About the same |
| What moved the cost | Last period's total, one row per cause, this period's total | Click the orange row: the largest open increase |
| Spend by service | Where the money goes | Look for a service you did not expect |
| Spend by | The split by account, Region or team | Find the owner of a large share |
| Savings found | What you could save each month | Click **Guide ›** and apply it yourself |

Switch **Summary | Details** at the top to change labels and columns. The
numbers stay the same: Summary uses plain names, and Details adds AWS service
names and usage types.

## Scope bar

| Control | What it does |
| --- | --- |
| Period | This month to date, one of the last three months, or Last 30 days |
| Compare | Previous period or Same period last year. Shows `none yet` until a full earlier period exists. |
| Accounts | All accounts, or one. Each option shows the account name and its ID. |
| Regions | All Regions, or one. It lists only Regions with cost in the period; a Region whose cost rounds to $0.00 is left out. Global holds cost that has no Region. |
| Team | All teams, or one. Reads `no tag` when no team tag splits the cost. |
| Learning until *date* | Shown while history is too short to detect increases. Totals, spend and savings work from day one. |

The header shows when cost was last read, for example `Updated 09:02 UTC`, or
`Stale since Nov 1` after a failed refresh. Click it for the last complete day,
the next refresh and `Paid requests today: N of 20`.

## The cost summary

| Card | Shows |
| --- | --- |
| Nov to date, or Oct cost | What you actually pay, after discounts, credits and commitments, with a small daily cost line |
| Change vs Oct | The amount, the percent, and Up, Down or About the same (within ±2%). A month to date compares with the same days of the earlier month. |
| Forecast December | The month-end forecast from AWS. Hover ⓘ for its likely range. With a budget, a line says Budget $X or Over budget by $X. |

- Hover ⓘ on any card for the measure, the last complete day and the data lag.
- Includes $X one-time under the change means a one-time charge, such as a
  support fee, is part of it.
- ≈ marks an estimated figure. See [Exact and estimated](#exact-and-estimated).

## What moved the cost

The chart starts with the earlier total, adds or subtracts one row per cause,
and ends with this period's total. The rows add up to the change.

| Column | Meaning |
| --- | --- |
| Name | The cause in plain words. Small causes are grouped as Everything else. |
| Service | The AWS service. Details adds the usage type. |
| Owner | The team that owns the row. Hidden when every row has the same owner. |
| Why | The change that likely started it, when Versus found one |
| Status | Open, Expected or Resolved |

The Why column never guesses:

| Text | Meaning |
| --- | --- |
| The change and who made it | The change that most likely started this row |
| Several changes fit; open the increase | More than one change fits equally well |
| No change found | Change history covers the window and nothing fits |
| Blank | Part of the change history is missing, so no change is named |
| No collector | Change history is not collected yet. Click **Collectors ›** to open AWS Settings. |
| Not connected | The account has cost but no Versus role. Click **Connect ›** to open AWS Settings. |

When no cause is above $50, the card says
`No driver above $50; the cost was steady`. To change that minimum, see
[FinOps setup](/agent/aws/configuration#finops-setup).

## Increases

Click a row in What moved the cost to open the increase.

![One AWS cost increase: the title sentence, daily cost before and after with the start day marked, where the increase came from by usage type, and the Why, Who and Fix cards](../../docs/images/aws-finops-increase-dark.png)

The title is one sentence, for example *Network traffic in Production went up
$1,980 in October*. Chips under it show when it started, its owner and its
status.

| Card | What it tells you |
| --- | --- |
| Daily cost before and after | Each day's cost, the start day marked, and `+$X/mo from now` |
| Where the increase came from | The increase by usage type and, when AWS names them, by resource. A chip names the cause: New, Used more, Price changed, One-time charge and similar. |
| Why | Up to three changes, each Likely or Possible, with the time and who made it. Click **Open in Changes ›** to see one. |
| Usage signal | The usage that grew, before and after, per day |
| Who | The owner and the rule that picked them, and whether an alert was sent |
| Fix | The matching saving: monthly amount, effort, risk and **View guide ›** |

When AWS keeps resource detail only for the last 14 days, resources are marked
Share by cost: each shows its part of the increase by what it billed. When
nothing fits, the Why card says No change found in the 48 h before, or Change
history incomplete when part of that window is missing.

An increase is a cost that stays clearly above its normal level for a few days
and adds at least $100 a month. Fees, credits, refunds and tax never count. An
increase that falls back to normal becomes Resolved.

| Action | What it does |
| --- | --- |
| **Mark expected…** | Admins. Give a reason and an end date up to 90 days ahead. The row stays in the chart so the totals still add up, and it reopens on the end date if the cost is still high. |
| **Reopen** | Undoes Mark expected |
| **Copy summary** | Copies what, why, who and the fix in a few lines for Slack or email |
| **Copy link** | Copies a link to this increase |
| **Explain with AI** | Asks the agent to explain the increase |
| **Read exact detail from AWS ›** | Admins. Reads one account and service by usage type and team. It costs one paid Cost Explorer request (about $0.01), asks you first, and is kept for the day. |

## Spend by service

A table of your top six services with their cost and share of the total, plus
Other for the rest. When the Spend by card has nothing to split, Spend by
service widens and lists what is inside each service.

## Savings

![Savings found table: each saving with its monthly amount, effort, risk and source, and Guide and Dismiss on each row](../../docs/images/aws-finops-savings-dark.png)

Savings found is a table with one row per saving, and the only place the
savings total appears.

| Column | What it shows |
| --- | --- |
| Saving | What to do, with its kind and any alternatives under it |
| Up to $/mo | The monthly saving. Hover it for the full amount. |
| Effort | Minutes, Hours or Days |
| Risk | No risk, Low risk or Needs testing |
| Source | Where the amount comes from: Bill, AWS estimate or List price |

Click **Guide ›** on a row for the steps to apply it yourself. Versus never
applies a saving. Admins can click **Dismiss** and give a reason to hide a
saving in Versus.

How the total is counted:

- One action per resource. When a resource has several savings, the largest
  counts; the others show under it with `or:` and are not added.
- A Savings Plan shows `before other savings` and is never added to the total.
- Checks that could not run are listed behind the warning icon, never shown as
  $0.

## Teams and tags

Every cost has an owner, picked by the first rule that matches:

| Order | Rule | The page says |
| --- | --- | --- |
| 1 | The team tag on the cost, `team` by default | `team=checkout tag` |
| 2 | The account owner from your config | `account owner from settings` |
| 3 | Neither | Unallocated |

Unallocated is a real row with its own share, never hidden. On Spend by team it
has a **Find untagged ›** link. The owner of an increase is the team with the
most cost on that line since it started.

Spend by offers Account, Region and Team only when that view splits the cost:
two or more values, the largest under 95%. When Team is off, the switch says
why:

| Reason | Fix |
| --- | --- |
| Team tag not active in billing | Activate the tag in Billing > Cost allocation tags. AWS applies it from that day on. |
| No team tag on this cost | Tag your resources, and add the key to the tag allowlist with the same case. |
| All cost has the same team | Nothing to fix. Team comes back when a second team appears. |

## Budgets and alerts

![Forecast card with its budget details open: the budget, its monthly amount and On track status](../../docs/images/aws-finops-budgets-dark.png)

Budgets come from your config file and from monthly cost budgets in AWS
Budgets. The page shows them read-only. To add one, see
[FinOps setup](/agent/aws/configuration#5-full-config-ownership-and-budgets).

| Status | When |
| --- | --- |
| On track | Below both limits |
| At risk | The forecast is above 90% of the budget |
| Over budget | This month's cost is above the budget |

Alerts go through your existing Versus channels (Slack, Teams, email):

| Alert | Sent |
| --- | --- |
| Increase | Once when it opens, and again only if its monthly impact doubles |
| Budget | Once when it turns At risk, once more if it turns Over budget, at most once each per month |

## The monthly report, PDF and CSV

![Two-page FinOps PDF report: the three cards, What moved the cost and Why the cost moved on page one; spend, savings found, expected increases and About this report on page two](../../docs/images/aws-finops-report-dark.png)

Open **Export** at the top of the page:

| Item | What you get |
| --- | --- |
| PDF | The report in a new tab, with your browser's print dialog. Save it as PDF. |
| CSV | The table you are looking at, with your filters |
| Copy summary | A few plain lines for Slack or email |
| Save as monthly report | Admins. Freezes a closed month so its numbers never change. |

The report fits on two pages and always prints light:

1. AWS cost report for the month: the three cards, What moved the cost, and
   Why the cost moved. Each numbered row in the chart has a matching entry in
   Why the cost moved. A row that went down gets its own sentence, for example
   *Virtual machines in prod cost $51 less than in October, from a lower unit
   price*.
2. Spend by service and by account (by team when tags split it), Savings found
   with effort, risk and owner, expected increases with their reasons, and
   About this report.

AWS can change last month's cost until it closes the bill on the 5th. Before
then the header says Not final, and PDF and CSV carry a `Not final` hint. Save
as monthly report says `Available after Nov 5` for last month and
`Available when the month ends` for this month.

## The Accounts tab

With 10 or more accounts, an Accounts tab lists every account with its status,
cost, change, top driver, top team and the last 30 days. Accounts are grouped
by the account groups in your config.

- Filter with **Cost only**, **New this month** or **Closed**.
- Search by name or ID, and sort by change or cost.
- Click **Export CSV** to download the list.

A Cost only account has cost through the management account but no Versus
role. Its Why column says Not connected.

## What you need

| Need | Detail |
| --- | --- |
| Cost Explorer turned on | Once, in the account that pays. Member accounts also need member account access from the management account. |
| Cost reads | The cost statement on the reader role, or `versus-cost-reader` in the management account. **Copy policy** on the page gives it. |
| Cost reads on in Versus | Off by default. Turn on **Cost** in AWS > Settings > Advanced, or in your config file. |
| Team tag (optional) | Activated as a cost allocation tag, and on the tag allowlist |
| A role with `infrastructure:view` or `finops:view` | Opens the page |
| A role with `infrastructure:settings:write` | Mark expected, Dismiss, Save as monthly report and Read exact detail |

Cost refreshes once a day after 09:00 by default. Versus makes at most 20 paid
Cost Explorer requests a day, about $0.20. Every step is in
[FinOps setup](/agent/aws/configuration#finops-setup).

## When data is missing

Missing cost is never shown as $0. When some cost is missing or skipped, a
warning icon shows next to the page title. Hover or focus it to see each gap
and its fix.

| What you see | Meaning | What you do |
| --- | --- | --- |
| What FinOps answers and What it reads, with **Turn on** | Cost reads are off, the default | Admins: click **Turn on**. Others see Ask an admin to turn on Cost Explorer reads. |
| Waiting for the first complete day of cost data | Cost reads are on; no full day has settled | Wait. A day is complete 24 hours after it ends. |
| Cost Explorer is not available for *account* | Cost Explorer was never opened, or member access is off | Follow the three steps on the card |
| `2 of 3 accounts` on the cards | One account's cost could not be read | Open the warning icon and click **Copy fix** on that account |
| Stale since *day* | The last refresh failed | Usually nothing: the last good data stays and the next refresh retries |
| Request cap reached: forecast and coverage skipped | The daily paid-request limit was reached | Wait for tomorrow, or click **Raise cap in Settings ›** |
| Today partial, with a dashed bar | Today is not complete | Nothing. It is left out of the total and never raises an increase. |
| Not final | Last month's bill is not closed | Wait for the 5th |
| No previous month, or No full October | No full period to compare with | Nothing. The change starts with the first full period. |
| Forecast Estimate | Too little history for the AWS forecast | Month to date plus the average of the last 7 complete days |
| Forecast Not enough history | Fewer than 7 complete days | Wait |
| Resources not named | Cost Explorer has no resource-level data for this | The amounts are complete. Turn on resource-level data in AWS (AWS may charge for it). |
| No account can read cost | Cost was read before; no account can read it now | Click **AWS settings ›**. The stored cost stays on the page. |
| Also billed in EUR | Cost in a second currency | Nothing. It is shown on its own, not converted. |

## Exact and estimated

Totals per account, service, team and Region are exact. A figure that crosses
more than two of them, such as one team's share of one service across
accounts, is an estimate. Only those carry ≈ and an Estimated split note.

## Tiers

| | OSS | Enterprise |
| --- | --- | --- |
| The whole page: cost, drivers, increases, savings, budgets, alerts, report, PDF, CSV, Accounts tab | Yes | Yes |
| Ask AI and the agent's cost tools | Yes | Yes |
| A finance role that sees FinOps without the other AWS pages | — | Yes |
| Cost limited to the accounts a role may see | — | Yes |
| Cost history | 13 months | Longer than 13 months |

A role limited to some accounts can read FinOps but not change it: budgets,
frozen reports and increase decisions act on the whole bill.

## Ask AI

Click **Ask AI** to ask about cost in plain words, for example "Why did AWS cost
go up in October?" The agent reads the same cost as the page and never changes
anything.

## See also

- [AWS Changes](/agent/aws/changes)
- [AWS Connector](/agent/connectors/aws)
