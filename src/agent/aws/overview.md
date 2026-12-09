# AWS Estate Overview

**See the state of every AWS account on one page.** Open **AWS > Overview**.
Every number links to the page that owns it, so you start here and go deeper
from what looks wrong.

![AWS Overview: the summary card with Accounts, Act now, Worth a look, Resources, Grouped and Changes by people, Needs attention with the top issues, the Accounts table, and Changes by people](../../docs/images/aws-overview-dark.png)

**Try it quickly:** [AWS Quickstart](/agent/aws/quickstart)

## Read the page in 30 seconds

| Part | What it tells you | What you do |
| --- | --- | --- |
| Scope bar | Which accounts and regions you are looking at | Pick one account or region to narrow every card |
| Summary card | The numbers, each a link | Click a number to open its page |
| Needs attention | The top five open issues | Click one to open it in Issues |
| Accounts | Each account with its resources and open issues | Click an account to see its groups in Topology |
| Changes by people | Recent changes people made to exposure or identity | Click **All changes ›** for the full list |

## Summary card

| Number | What it counts | Opens |
| --- | --- | --- |
| **Accounts** | Accounts read in full, out of all, for example `3/4` | [Coverage](/agent/aws/coverage) |
| **Act now** | Open issues to fix first | [Issues](/agent/aws/issues), filtered to Act now |
| **Worth a look** | Open issues to check when you can | Issues, filtered to Worth a look |
| **Resources** | Resources Versus found | [Topology](/agent/aws/topology) |
| **Grouped** | The share of resources that belong to a group | Topology, at the groups level |
| **Changes by people, 24 h** | Changes people made in the last 24 hours | [Changes](/agent/aws/changes) |

A count Versus could not read shows `—`, never `0`. A count like `75+` is at
least 75: some data was not read. When something was not read, a warning line
at the foot of the card says **Data not complete**, with **Details ›** to
Coverage.

## Needs attention

The five most urgent open issues, each with its severity (**Critical**,
**High**, **Medium**, **Low**), account, region and when it started. Click
**All issues ›** for the rest.

| Text | Meaning |
| --- | --- |
| **Nothing needs attention** | Every account was read, and nothing is open |
| **Not assessed: no account was read** | Versus has nothing to judge yet. Check [Coverage](/agent/aws/coverage). |

## Accounts

One row per account: its name, its role (for example **Hub**), its
**Resources** and its open **Issues**. Click the issues count to see them.

An account Versus could not read shows the reason in a dashed box, for
example access denied. Accounts that Versus sees links to but has not
connected are counted under **Other accounts** at the end of the card.

## Changes by people

Up to three recent changes people made that touch exposure (what is reachable
from outside) or identity (who can do what). Each line names the resource, the
account and who made it. Click **All changes ›** to open
[Changes](/agent/aws/changes).

**No changes by people to exposure or identity** means none in the window.

## Find a resource

Type in **Search resources** at the right of the scope bar. Pick a result to
open it in Topology.

## When the page is empty

| What you see | What you do |
| --- | --- |
| **The AWS connector is off.** | Turn it on: set `connectors.aws.enable: true`, see [AWS Configuration](/agent/aws/configuration#configuration). |
| **No AWS account is connected.** | Click **Connect an account ›** |
| **You don't have access to AWS Overview** | Ask an owner or admin for access |
