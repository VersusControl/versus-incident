# AWS Coverage

See what Versus could not read in your AWS accounts, why, and how to fix it.
When another AWS page is missing data, its warning icon links here with
**Details ›**. You can also open AWS > Coverage from the sidebar.

![AWS Coverage: the summary card with Accounts, Not read, Capped and Off in AWS and a Read again button, then the Not read, Capped and Off in AWS sections](../../docs/images/aws-coverage-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Summary card | How many accounts were read in full, and how many gaps of each kind | Click **Read again** after a fix |
| Not read | Data Versus could not read at all | Copy the fix and add it to the role |
| Capped | Data Versus read only part of, because it reached a limit | Raise the limit, or accept it |
| Off in AWS | Features turned off in your account, so a check cannot run | Turn them on in AWS if you want the check |
| Not gaps | Settings not set, services not offered, Regions not turned on | Nothing. These are answers, not gaps. |
| Slower reads | Reads Versus runs less often, by account | Nothing, or raise calls per day |

Every source was read means there is nothing to fix.

The Regions list shows the Regions where you have resources, plus any Region
with a gap of its own, so you can open the gap from there.

## Not read

Each row names what was not read, where, and what it hides, for example
`Hides: scaling groups and their instances`.

| Action on the row | What it does |
| --- | --- |
| **Copy fix** | Copies the IAM statement to add to the read role in each account. Open the row to see it first. |
| **Settings ›** | The account itself could not be read. Fix it in AWS > Settings. |
| **Label accounts ›** | Versus sees accounts it cannot name. Label them in Topology. |
| **Plan** | The service needs a higher AWS Support plan. |

After you add a permission, click **Read again**.

## Capped

Each row says how much was read, for example `3,000+ read`, and what stopped
it. Versus keeps the data it already had and shows the rest as capped.

| Link on the row | When |
| --- | --- |
| **Raise calls per day ›** | The daily call budget is the limit. See [Daily call budget](#daily-call-budget). |
| **Budget in Settings ›** | The budget for one run of that read is the limit. It opens Collection cost in AWS > Settings. |

## Off in AWS

A feature such as AWS Config or Security Hub is off in the account, so the
checks that need it cannot run. Each row says where it is off, for example
`Off in 16 of 18 Regions`, and lists the checks it blocks.

Versus never turns on a billed AWS service. Click
**What each costs, in Settings ›** to see the AWS price of each one before you
decide.

## Daily call budget

Every call Versus makes to AWS is recorded in your CloudTrail, and services
that read those events (GuardDuty, a second trail, your log pipeline) may charge
for them. Each account has a daily call budget of 20,000 calls by default.

When an account comes close, Versus reads inventory and policies less often, so
the most useful data keeps flowing. The first read of a new account does not
count against the budget.

| Where | What you see |
| --- | --- |
| Coverage, Slower reads | `Slowed to every 20 min by the daily call budget`, or `Waiting for the daily call budget` |
| Coverage, Capped | Rows the budget held, with **Raise calls per day ›** |
| AWS > Settings, Collection cost | Calls a day, with each account's use against its budget |

### Raise calls per day

1. Click **Raise calls per day ›** on a Coverage row. It opens the Calls a day
   row in AWS > Settings.
2. Check Calls 24 h and Estimate a month on the same card, so you know what
   more calls may cost.
3. Raise the budget in `connectors.yaml`, then restart Versus:

   ```yaml
   connectors:
     aws:
       budgets:
         calls_per_day: 40000
   ```

   With Helm, set it in your values file:

   ```yaml
   connectors:
     aws:
       budgets:
         callsPerDay: 40000
   ```

4. Back on Coverage, click **Read again**.

When an account says Too low for health and change-feed reads, the budget is
below what those reads alone need. Raise it, or those reads stay slowed.

## Who can do what

| Action | Who |
| --- | --- |
| Open the page | Anyone who can see the AWS pages |
| Read again | Admins. Others see Your role can't start a read. |
| Change a budget | Whoever manages the Versus configuration |

## See also

- [AWS Configuration](/agent/aws/configuration)
- [AWS Estate Overview](/agent/aws/overview)
- [AWS Connector](/agent/connectors/aws)
