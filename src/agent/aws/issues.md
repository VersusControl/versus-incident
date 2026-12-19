# AWS Issues

See what is wrong in your AWS accounts, why, and how to fix it. Open
AWS > Issues. Versus checks your resources for reliability and security
problems and lists them here, most urgent first.

Versus only reads your accounts. Every fix is a step you take yourself.

![AWS Issues: the summary card with Open, Critical, High, Worth a look and Accounts, the Kind, Severity and State filters, and the Open tab listing issues with severity, likely cause and state](../../docs/images/aws-issues-dark.png)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which accounts and Regions you are looking at | Narrow to one account or Region, or search |
| Summary card | Open, Critical, High, Worth a look, and accounts read | Click Accounts to see what was not read |
| Filters | Kind, Severity and State | Narrow the list |
| Open and Rejected tabs | Issues to act on, and the ones you set aside | Click an issue to open it |
| Not assessed | Checks that could not run, and the permission they need | Click **Copy** and add the permission to the role |

The Regions list shows only the Regions where you have resources. When some
data was not read, a warning icon shows next to the page title; hover it to see
what is missing.

## Find an issue

| Control | What it does |
| --- | --- |
| Kind | All, Reliability or Security |
| Severity | Critical, High, Medium or Low |
| State | Open, Acknowledged or Came back (it was fixed and is back) |
| Search issues | Matches the issue title, the owner, or the account name |
| Act now or Worth a look chip | Shown when you come from the Overview. Click **×** to clear it. |

Each row shows the severity, the issue with its account and Region, the likely
cause when Versus found one, and the state. Rows per page sets 20, 50 or 100.

The list refreshes by itself. When it changes while you are on a later page,
the page says The list has changed. Click **Show latest** to go back to the
first page.

## Open an issue

![One AWS issue: the title with its severity and state, Acknowledge and Reject buttons, the Evidence, Likely cause and What to do cards on the left, and Impact and Activity on the right](../../docs/images/aws-issue-detail-dark.png)

| Card | What it tells you |
| --- | --- |
| Targets | For issues with targets, such as a load balancer's, the state of each target, problems first |
| Evidence | Each fact behind the issue, marked Proven, Assumed or Not read |
| Likely cause | The change that most likely started it, and who made it. Click **Open in Changes** to see it. |
| What to do | The steps to fix it, with a copy button on each command and the console path |
| Impact | A map of what the resource connects to. Click **Open in Topology** to see more. |
| Activity | What happened to the issue, newest first |

When an issue says Can't confirm, its data was not read in the latest read, so
the issue stays as last seen.

Click **Acknowledge** to tell your team you have seen it. The issue stays open
and still counts.

## Reject an issue

Reject an issue that does not apply to you, for example a bucket that is meant
to be public.

1. Click **Reject…** on the issue. To reject several at once, tick them in the
   list and click **Reject…** in the bar that appears, up to 200 at a time.
2. Fill in **Why doesn't this apply?**, up to 500 characters.
3. Optional: pick a **Review on** date. On that date the issue comes back.
4. Click **Reject**.

A rejected issue leaves the counts and alerts. It comes back by itself if its
evidence changes or its severity rises.

The Rejected tab lists each rejected issue with who rejected it, when and why.
Click **Reopen** to put one back in the list.

## Export a report

Open **Export** and pick PDF. The report opens in a new tab with your
browser's print dialog, using the filters you have on the page.

![AWS issues report: the deployment name, accounts, Regions and filters, the summary numbers, and the Act now, Worth a look and Rejected sections](../../docs/images/aws-issues-report-dark.png)

The report holds:

- the accounts, Regions and filters in use;
- the summary numbers, and a line naming each source that was not read;
- the Act now, Worth a look and Rejected sections, with the likely cause, what
  to do and, for rejected issues, the reason.

A report holds up to 1,000 issues. With more, it says how many it includes;
narrow the filters to see the rest.

## Who can do what

| Action | Who |
| --- | --- |
| See issues and export | Anyone who can see the AWS pages |
| Acknowledge, reject and reopen | Users with the issues write permission. Others do not see the buttons. |

## When the page is empty

| What you see | Meaning |
| --- | --- |
| No open issues | Every account was read, and nothing is open |
| No open issues match these filters | Clear a filter |
| Not assessed: no account was read | Versus has nothing to judge yet. Check Coverage. |
| This issue is no longer kept. | Versus no longer stores this issue. Click **All issues ›**. |

## See also

- [AWS Resources](/agent/aws/resources)
- [AWS Changes](/agent/aws/changes)
- [AWS Coverage](/agent/aws/coverage)
- [AWS Connector](/agent/connectors/aws)
