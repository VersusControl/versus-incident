# AWS Coverage

**See what Versus could not read in your AWS accounts, why, and how to fix
it.** A page that is missing data never shows it as zero: it says
**Data not complete**, and **Details ›** brings you here. You can also open
Coverage from **Accounts** on the Overview or Issues summary card, or from
**Coverage ›** in **AWS > Settings**.

![AWS Coverage: the summary card with Accounts, Not read, Capped and Off in AWS and a Read again button, then the Not read, Capped and Off in AWS sections](../../docs/images/aws-coverage-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Summary card | How many accounts were read in full, and how many gaps of each kind | Click **Read again** after a fix |
| **Not read** | Data Versus could not read at all | Copy the fix and add it to the role |
| **Capped** | Data Versus read only part of, because it reached a limit | Raise the limit, or accept it |
| **Off in AWS** | Features turned off in your account, so a check cannot run | Turn them on in AWS if you want the check |
| **Not gaps** | Settings not set, services not offered, regions not turned on | Nothing. These are answers, not gaps. |
| **Slower reads** | Reads Versus runs less often, by account | Nothing, or raise calls per day |

**Every source was read** means there is nothing to fix.

## Not read

Each row names what was not read, where, and what it hides, for example
`Hides: scaling groups and their instances`.

| Action on the row | What it does |
| --- | --- |
| **Copy fix** | Copies the IAM statement to add. Open the row to see it first: **Add this to the read role in each account, then read again**. |
| **Settings ›** | The account itself could not be read. Fix it in **AWS > Settings**. |
| **Label accounts ›** | Versus sees accounts it cannot name. Label them in Topology. |
| **Plan** | The service needs a higher AWS Support plan. |

After you add a permission, click **Read again**. The toast says
**Reading again**.

## Capped

Each row says how much was read, for example `3,000+ read`, and what stopped
it. Versus keeps the data it already had and shows the rest as capped.

The row links to the setting that holds it:

- **Raise calls per day ›** when the daily call budget is the limit. See
  [Daily call budget](#daily-call-budget).
- **Budget in Settings ›** otherwise: the budget for one run of that read, in
  **AWS > Settings > Collection cost**.

## Off in AWS

A feature such as AWS Config or Security Hub is off in the account, so the
checks that need it cannot run. Each row says where it is off, for example
`Off in 16 of 18 Regions`, and `Can't run:` with the checks it blocks.

Versus never turns on a billed AWS service. **What each costs, in Settings ›**
shows the AWS price of each one before you decide.

## Daily call budget

Every call Versus makes to AWS is recorded in your CloudTrail, and services
that read those events (GuardDuty, a second trail, your log pipeline) may
charge for them. To keep that cost predictable, each account has a daily call
budget: **20,000 calls a day** by default.

When an account comes close, Versus reads inventory and policies less often,
so the most useful data keeps flowing. You see:

| Where | What you see |
| --- | --- |
| Coverage, **Slower reads** | `Slowed to every 20 min by the daily call budget`, or `Waiting for the daily call budget` |
| Coverage, **Capped** | Rows the budget held, with **Raise calls per day ›** |
| **AWS > Settings > Collection cost** | **Calls a day** under **Budget per cycle**, with each account's use against its budget, and `Slowing reads to stay under it` |

The first read of a new account is not counted against the budget.

### Raise calls per day

1. Click **Raise calls per day ›** on a Coverage row. It opens
   **AWS > Settings** at the **Calls a day** row of **Collection cost**.
2. Check **Calls 24 h** and **Estimate a month** on the same card, so you know
   what more calls may cost.
3. Raise the budget in the server configuration, then restart Versus:

   ```yaml
   connectors:
     aws:
       budgets:
         calls_per_day: 40000
   ```

   With Helm, `--set connectors.aws.budgets.callsPerDay=40000`.

4. Back on Coverage, click **Read again**.

**Too low for health and change-feed reads** under an account means the
budget is below what health and change reads alone need. Raise it, or those
reads stay slowed.

## Who can do what

| Action | Who |
| --- | --- |
| Open the page | Anyone who can see the AWS pages |
| **Read again** | Admins. Others see **Your role can't start a read**. |
| Change a budget | Whoever manages the Versus configuration |
