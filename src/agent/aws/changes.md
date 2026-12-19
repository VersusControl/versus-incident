# AWS Changes

See who changed what in your AWS accounts, which change most likely started an
alarm, and how your resources differ from an earlier time. Open AWS > Changes.
The page reads CloudTrail and never acts on AWS.

![AWS Changes page: scope bar, summary card with a likely cause, activity grid, and the Changes and Compare cards side by side](../../docs/images/aws-changes-overview-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which accounts, Regions, services and time you are looking at | Narrow to the account, Region or service you care about |
| Warning icon | Shown next to the title only when some data in the window is missing | Hover it to see each gap and its fix |
| Summary card | How many changes, by whom, and the likely cause of an alarm | Click **Show ›** on the likely cause |
| Activity grid | When changes happened, per actor type, with alarms marked | Look for a burst next to a red alarm line |
| Changes list | One plain sentence per change, newest first | Click **Details ›** to see the API call and fields |
| Compare | What differs between two times | Pick a from and a to time |

## Scope bar

| Control | What it does |
| --- | --- |
| Accounts | All accounts, or one. Each option shows the account name and its ID. |
| Regions | All Regions, or one. It lists the Regions with changes in the window and any Region not read in full. Global holds changes to global services such as IAM. |
| Services | The services with changes in the window, each with its count. See [Services filter](#services-filter). |
| Search | Matches change sentences and API names, for example `s3:PutBucketPolicy`. Press Enter to search. |
| 1h, 24h, 7d | The time window, at the right of the summary card. In OSS, 7d shows a lock. |

When you follow a link to an exact span, a chip shows it, for example
`14:00 – 16:00`. Click **×** on the chip to go back to the window.

### Services filter

![Services filter panel open with a checkbox per service and its change count, RDS and IAM checked](../../docs/images/aws-changes-services-filter-dark.png)

RDS and IAM are checked by default. A busy account writes thousands of routine
changes from AWS Config, Athena and Auto Scaling, and the default keeps the
page on what usually matters.

- Open **Services** and tick the services you want. Select all and Clear sit
  in the panel; Clear shows every service.
- Unchecked services stay listed with their counts, so you can see what is
  hidden.
- Your choice is saved for you and comes back on your next visit, in any
  browser.
- The filter narrows the numbers, the grid, the list and Compare. It never
  hides missing-data warnings or the likely cause.

A shared link with a service filter shows the sender's services for that view.
Your saved choice changes only when you use the panel.

## Summary card

![Summary card with Changes, By people, Automation and Accounts counts, a likely cause and the top actors](../../docs/images/aws-changes-summary-warning-dark.png)

### The numbers

| Number | What it counts |
| --- | --- |
| Changes | Every change in the window and filter |
| By people | Changes from console sessions or the AWS CLI |
| Automation | Pipelines, web-identity roles, roles a service acts through, and SDK callers |
| AWS service | Changes AWS made on your behalf |
| Unknown actor | Shown only when a change has no principal name |
| Failed calls | Change attempts that AWS refused; red when above 0 |
| Accounts | Accounts in scope read in full, out of all in scope, for example `1/2` |

A number shows `—` while the first read runs or while a new filter loads. Top
actors lists up to five actors with their change counts.

### Likely cause

When an alarm is in scope, the card names the change that most likely started
it: time, sentence, account and Region.

- Click **Show ›**. The list scrolls to the row and the grid outlines its
  cell.
- Not in your service filter means the change is in a service you unchecked.
  **Show ›** adds that service for this view only.
- When no change can be named, the row says why. Hover it to see where Versus
  looked.

| Text | Meaning |
| --- | --- |
| no change matches this alarm | Nothing in the searched span fits the alarm |
| can't tell which resource this alarm watches | The alarm's resource is not known |
| not enough data to tell | Data is missing where the cause would be |
| start time unknown, so not enough data to tell | The alarm has no start time |

### No changes

The card says No changes in the last 24 h only when no data is missing. With a
filter it names the services, for example No RDS or IAM changes in the last
24 h. Below it, `Last change before this window: 3 d ago` tells you how quiet it
has been.

## Missing data

When some data in the window is missing, a warning icon shows next to the page
title. No icon means the numbers are full counts.

![The warning icon next to the page title, open on its list of warnings with a Details link](../../docs/images/aws-page-warnings-dark.png)

Hover or focus the icon. The first line names the first cause, for example:

```text
Data not complete after 20:42: Versus can't read CloudTrail in Staging.
```

Below it you see each gap with its account, Region, span and reason. Use the
link on the gap to fix it:

- **Copy fix** copies the IAM statement for a missing permission.
- **Reconnect ›** opens AWS Settings for a disconnected account.
- **Raise calls per day ›** opens the daily call budget.
- **Details ›** opens Coverage.

While Versus reads an account for the first time, the icon says Reading the
last 24 h….

### Gaps and their reasons

A gap is a stretch of time Versus could not read. It shows behind the warning
icon and as a hatched band on the grid.

| Reason on the page | Fix |
| --- | --- |
| CloudTrail not readable | Add the missing permission to the reader role. **Copy fix** gives the statement. |
| CloudTrail throttled the collector | Usually nothing: later reads fill the gap. If it keeps happening, find the other caller of `LookupEvents` in that account. |
| too many events to fetch in time | Raise `page_budget`. See [Tune Changes](#tune-changes). |
| the collector was not running | Check that Versus was running. |
| not checked yet | Wait. The first read of an account takes a few minutes. |
| before the account was connected | Nothing to fix. Versus has no history before the connect. |
| older than the kept change history | Pick a later time, or keep history longer with `change_retention`. |
| Region not enabled in AWS | Opt in to the Region in the AWS console, or remove it from the account's Regions. |
| credentials not valid | Fix the credentials, then click **Reconnect ›**. |
| account disconnected | Click **Reconnect ›**. Rows after the disconnect carry an `as of` chip. |
| could not assume the reader role | Check the role ARN and its trust policy, then reconnect. |
| the credentials belong to another account | Point the account at credentials for that account, then reconnect. |
| global changes (IAM, Route 53, CloudFront, …) unknown | Global changes are read from `us-east-1`. Fix the read there. |

The newest few minutes are drawn with a dashed outline on the grid. CloudTrail
delivers events late, so those minutes settle on a later read. They never raise
a warning.

## Activity grid

![Activity grid with rows for Automation, Person, AWS service and Errors, a hatched gap band, a red alarm line and the 4 alarms chip](../../docs/images/aws-changes-grid-gap-dark.png)

| You see | Meaning |
| --- | --- |
| Rows | Automation, Person, AWS service, Unknown (only when present) and Errors, each with its total |
| Columns | 5 minutes on 1h, one hour on 24h, and 6 hours on 7d |
| Shading | 1–99, 100–999, 1,000 or more. Hover a cell for the exact count. |
| Hatched band | A gap. Hover it for the account, Region, span and reason. |
| Lighter hatch behind a count | Part of the scope is unknown for that hour. Hover it to see which account. |
| Red vertical line | An alarm start. Hover it for the alarm name. |
| Alarms chip, for example `4 alarms ▾` | Click it to list each alarm with its account, Region and start |
| Outlined cell | The likely cause |

Busiest hour shows under the grid when an hour holds 100 changes or more.

## Changes list

Each row is one plain sentence, newest first, with its time and actor. Account
and Region chips appear when you look at more than one.

| On a row | Meaning |
| --- | --- |
| Likely cause tag | The change the summary card names |
| Equally likely tag | Another change that fits the alarm just as well |
| `after the alarm` | The change happened after the alarm started |
| *value hidden* | A value Versus never shows: a secret-shaped field, or a tag value |
| `as of 16:19` chip | The row is after its account's read coverage ends |
| `Error burst from …` | Failed attempts by one principal, close in time |
| `N changes` | A group, such as one pipeline run on one stack |

- Click **Details ›** to see the API call, where it happened and the
  resources. Field lines show `before → after`.
- Click **Expand ›** to open a burst or group.
- Click **Load more** at the end of the list for the next page.

Sign-ins, tokens and read-only calls are not changes, so they are never listed
or counted. Routine agent updates, such as `ssm:UpdateInstanceInformation`, are
counted but hidden. Click **Show N routine agent updates** to list them.

## Compare

![Compare card from 21:08 to Now: 0 added, 0 removed, 6 changed, field lines with before and after values, and 2 groups not compared](../../docs/images/aws-changes-compare-dark.png)

Compare shows how your resources at one time differ from another.

1. Pick **from**: 1, 3, 6, 12 or 24 h ago. The default is 6 h ago.
2. Pick **to**: Now, or a whole hour between from and now.
3. Read the counts of added, removed and changed resources.

Each changed resource lists its fields as `before → after`. Click
**Show N more ›** to list the rest.

- Nothing differs between 14:00 and now, with Both snapshots complete, means a
  full, empty compare.
- Click **N groups not compared ▾** to see each group left out and why. Click
  **Use 14:00 for a full compare** to move from to the earliest full time.
- Compare not available for 14:00 means no snapshot covers that time. Click
  **Use …** to jump to the earliest full compare.

## Tiers

| | OSS | Enterprise |
| --- | --- | --- |
| Window | 1h and 24h | Adds 7d |
| Compare from | Up to 24 h back | Adds 2, 3, 7, 14 and 30 days back, as far as snapshot history is kept (7 days by default) |

## Permissions

| Who | Needs | Why |
| --- | --- | --- |
| The AWS reader role, in each account | `cloudtrail:LookupEvents` | Reads CloudTrail event history. No trail is required. |
| The Versus user | `infrastructure:view` | Opens the page |

The read-only policy and the `versus-reader` role already include
`cloudtrail:LookupEvents`. Global changes are read through `us-east-1`, so the
role must work there too.

## Tune Changes

The defaults suit most accounts. Change these in `connectors.yaml` only when
the page asks you to, then restart Versus:

```yaml
connectors:
  aws:
    collect:
      history:
        change_retention: 336h   # how long changes are kept
      changes:
        overlap: 15m             # raise when the page reports late events
        page_budget: 0           # raise (up to 1000) for "too many events to fetch in time"
        read_cap: 20000          # raise when the collector hits its cap
```

With Helm, set the same keys in your values file:

```yaml
connectors:
  aws:
    collect:
      history:
        changeRetention: 336h
      changes:
        overlap: 15m
        pageBudget: 0
        readCap: 20000
```

Every other key is in [Connector options](/agent/aws/configuration#connector-options).

## Troubleshooting

| What you see | Fix |
| --- | --- |
| Reading the last 24 h… for a long time | The first read takes a few minutes on a busy account. If an account fails, the warning names it. |
| Only RDS and IAM changes | That is the default filter. Open **Services** and tick more, or click **Clear** for all. |
| The likely cause is in a service you unchecked | It still shows, marked Not in your service filter. Click **Show ›**. |
| `N late events caught` | Raise `overlap`. |
| `This server's clock is N s off AWS time` | Sync the server clock (NTP). |
| `The collector hit its cap, so more changes exist` | Narrow the window or filter, or raise `read_cap`. |
| 7d is locked | The 7-day window is part of Enterprise. |
| You don't have access to AWS Changes | Ask an owner or admin for a role with `infrastructure:view`. |

## Ask AI

Click **Ask AI** at the top of the page to ask about changes in plain words, for
example "What changed in Production before the checkout alarm?" The agent sees
the same history, gaps and likely cause as the page, for every service.

## See also

- [AWS Configuration](/agent/aws/configuration#changes-setup)
- [AWS Issues](/agent/aws/issues)
- [AWS Connector](/agent/connectors/aws)
