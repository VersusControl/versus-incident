# AWS Connector

See your AWS accounts in one place: what needs attention, how your resources
connect, who changed what, what Versus could not read, and what your AWS bill
is doing.

Versus reads your accounts through a read-only role and never changes
anything in them. The same AWS context is available to the AI agent: click
**Ask AI** at the top of any AWS page to ask about it in plain words.

## Get started

New to the connector? The [AWS Quickstart](/agent/aws/quickstart) connects one
account with a read-only access key, on Docker Compose or Helm. For
production, [AWS with an IAM role](/examples/aws-connect-role) connects
accounts from **AWS > Settings** with a read-only role. For config files,
several accounts and every setting, see
[AWS Configuration](/agent/aws/configuration).

## AWS pages

Open **Connectors > AWS** in the sidebar. Every page has the same scope bar:
pick **Accounts** and **Regions** to narrow what it shows.

### Overview

One summary card with the numbers that matter, each linking to the page that
owns it: accounts read, issues to **Act now** and **Worth a look**, resources,
how many are grouped, and changes by people in the last 24 hours. Below it,
**Needs attention**, your **Accounts**, and **Changes by people** to exposure
or identity. See [Estate Overview](/agent/aws/overview).

![AWS Overview with the summary card, Needs attention, the Accounts table and Changes by people](../../docs/images/aws-overview-dark.png)

### Issues

The problems Versus found in your accounts, most urgent first. Filter by kind,
severity and state, open an issue for its evidence, likely cause and steps to
fix it, and reject what does not apply. **Export > PDF** prints the list as a
report. See [AWS Issues](/agent/aws/issues).

![AWS Issues with the summary card, Kind, Severity and State filters, and the Open and Rejected tabs](../../docs/images/aws-issues-dark.png)

### Topology

A map of your accounts, the groups inside each account, and what one resource
connects to. Choose which links to draw with **Lens**, or switch to **List**.
See [AWS Topology](/agent/aws/topology).

![AWS Topology map of the groups in one account, with their links](../../docs/images/aws-topology-dark.png)

### Coverage

What Versus could not read, why, and how to fix it: missing permissions,
reads that hit a limit, and features that are off in AWS. Open it from
**Accounts** on the Overview or Issues summary card, or from **Coverage ›** in
Settings. See [AWS Coverage](/agent/aws/coverage).

![AWS Coverage with Not read, Capped and Off in AWS counts and a Read again button](../../docs/images/aws-coverage-dark.png)

### Changes

Who changed what, which change most likely started an alarm, and how your
resources differ from an earlier time. See [AWS Changes](/agent/aws/changes).

![AWS Changes with the summary card, the activity grid, and the Changes and Compare cards](../../docs/images/aws-changes-overview-dark.png)

### FinOps

This month's spend, what moved it and why, who owns each part, and where you
can save. Cost is off until you turn it on. See [AWS FinOps](/agent/aws/finops).

![AWS FinOps with the cost, change and forecast cards and What moved the cost](../../docs/images/aws-finops-overview-dark.png)

## Settings

**AWS > Settings** lists your accounts with their status, readable services,
regions and request rate. Use it to add, recheck, reconnect or remove an
account, see what Versus calls cost in **Collection cost**, and turn on
optional data such as cost in **Advanced**.

![AWS Settings with the Accounts list, Collection cost and the Privacy card](../../docs/images/aws-settings-dark.png)

For every setting, see [AWS Configuration](/agent/aws/configuration).
