# AWS with an IAM role

Connect an AWS account to Versus with a read-only IAM role, created with
Terraform. Versus assumes the role with an External ID, so there is no
long-lived key to store or rotate. Use this for production. To try Versus with
an access key instead, see the [AWS Quickstart](/agent/aws/quickstart).

The connect panel in **AWS > Settings** also offers CloudFormation
quick-create and a CLI script
([`scripts/aws`](https://github.com/VersusControl/versus-incident/tree/dev/scripts/aws)).
They create the same role. This page walks the Terraform path.

| Name on this page | What it is |
| --- | --- |
| Versus principal | The IAM role Versus itself runs with, for example `versus-app` |
| `versus-reader` | The read-only role Terraform creates in the account you connect |
| External ID | A secret Versus generates for each connect. The role trusts Versus only when it is sent. |
| `111122223333` | The account you connect, in the examples |
| `999988887777` | The account Versus runs in, in the examples |

## Before you start

You need:

- Terraform 1.5 or newer.
- The AWS CLI v2, signed in to the account you connect, with permission to
  create IAM roles. Check:

  ```bash
  aws sts get-caller-identity --query Account --output text
  ```

  Expected output: the account ID, for example `111122223333`.

- Versus running in AWS with an IAM role of its own: IRSA or Pod Identity on
  EKS, an ECS task role, or an EC2 instance profile. This role is the Versus
  principal. For EKS, see [AWS on EKS](/examples/aws-eks-irsa-pod-identity).
- The AWS connector turned on. In `connectors.yaml`:

  ```yaml
  connectors:
    aws:
      enable: true
  ```

  With Helm, `--set connectors.aws.enable=true`. Restart Versus after the
  change.

- The Versus principal allowed to assume `versus-reader`. Attach this policy
  to it:

  ```json
  {
    "Version": "2012-10-17",
    "Statement": [
      {
        "Effect": "Allow",
        "Action": "sts:AssumeRole",
        "Resource": "arn:aws:iam::*:role/versus-reader"
      }
    ]
  }
  ```

- For cost on the FinOps page: Cost Explorer turned on in the account, from
  the [Billing and Cost Management console](https://console.aws.amazon.com/costmanagement/home).

## 1. Start in Settings

**1. Open the panel.** In Versus, open **AWS > Settings**. With no account
yet, the **Connect account** panel opens by itself. Otherwise click
**Add account**.

![AWS Settings with the Connect account panel open at the Method step: CloudFormation quick-create selected and marked Recommended, and the Versus principal ARN to copy](../docs/images/aws-settings-add-account-dark.png)

**2. Pick Terraform.** Under **How do you want to connect?**, choose
**Terraform**. Copy the **Versus principal ARN**, for example
`arn:aws:iam::999988887777:role/versus-app`. Click **Continue**.

**3. Get the External ID.** On **Check access**, type the ARN the role will
have. Terraform always names it `versus-reader`:

```text
arn:aws:iam::111122223333:role/versus-reader
```

The **External ID** appears under it. Reveal it and copy it. Treat it like a
password.

Keep the panel open until step 4. Each time you open it, Versus makes a new
External ID.

## 2. Write the Terraform files

**1. Create a folder.**

```bash
mkdir versus-reader && cd versus-reader
```

**2. Create `main.tf`.** It uses the module the panel shows:

```hcl
terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

variable "versus_principal_arn" {
  type = string
}

variable "external_id" {
  type      = string
  sensitive = true
}

module "versus_reader" {
  source               = "git::https://github.com/VersusControl/versus-incident.git//scripts/aws/terraform/versus-reader?ref=dev"
  versus_principal_arn = var.versus_principal_arn
  external_id          = var.external_id

  # Cost, Security Hub, AWS Config and Trusted Advisor reads. Off by default.
  # Cost Explorer is billed per request.
  optional_data = false

  tags = {
    owner = "platform"
  }
}

output "role_arn" {
  value = module.versus_reader.role_arn
}
```

IAM is global, so the provider region only picks the API endpoint.

| Module input | Required | What it is |
| --- | --- | --- |
| `versus_principal_arn` | Yes | The Versus principal ARN from the panel. Only an IAM role ARN is accepted. |
| `external_id` | Yes | The External ID from the panel: 16 to 1224 characters, no spaces. |
| `optional_data` | No, default `false` | `true` adds the cost reads for FinOps, plus Security Hub, AWS Config and Trusted Advisor reads. |
| `tags` | No, default `{}` | Tags on the role. |

**3. Create `terraform.tfvars`** with the two values from the panel:

```hcl
versus_principal_arn = "arn:aws:iam::999988887777:role/versus-app"
external_id          = "paste-the-external-id-here"
```

This file holds the External ID. Keep it out of version control, and keep
the Terraform state as private as the External ID, because the state holds
it too. To keep it out of the file, leave `external_id` out and load it
with `read`, so it never lands in your shell history:

```bash
printf "External ID: "; read -rs TF_VAR_external_id; echo; export TF_VAR_external_id
```

## 3. Create the role

**1. Download the module and the AWS provider.**

```bash
terraform init
```

Expected output ends with `Terraform has been successfully initialized!`

**2. Check the plan.**

```bash
terraform plan
```

Expected output: `Plan: 3 to add, 0 to change, 0 to destroy.` The role and
its two inline policies: the reads and the denies. With `optional_data = true`, it is `4 to add`.

**3. Apply.**

```bash
terraform apply
```

Type `yes` when it asks. Expected output ends with
`Apply complete! Resources: 3 added, 0 changed, 0 destroyed.`

**4. Read the role ARN.**

```bash
terraform output -raw role_arn
```

Expected output: `arn:aws:iam::111122223333:role/versus-reader`.

## 4. Check access and connect

**1. Check access.** Back in the panel, make sure **Role ARN** matches the
output above, then click **Check access**.

Success looks like this:

- **Role assumed in** a few milliseconds, with a green check.
- **Service access** fills in. Most services show **Readable**. **Not used**
  and **Not on this support plan** are fine.
- A **Denied** service shows the exact permission to add. Add it to the role
  now, or click **You can fix this later**.

**2. Pick regions.** Click **Continue to regions**. Name the account, for
example `Production`. Regions with resources are already ticked; regions the
account has not opted in to show **Not enabled**.

**3. Click Connect account.** The account appears in the **Accounts** list
and starts its first sync. When it is done, it shows **Connected** with a
count such as `22 of 24 readable`.

![AWS Settings: the answer line, the Accounts list with status, services, regions and API use, the Collection cost card, the Privacy card and Advanced](../docs/images/aws-settings-dark.png)

To turn on cost later, set `optional_data = true`, run `terraform apply`, and
turn on cost in **AWS > Settings > Advanced > Optional data**.

## Add more accounts

Each account gets its own role and its own External ID. For each account,
open the panel again and do [Start in Settings](#_1-start-in-settings),
then add a provider and a module block for it. With one AWS CLI profile per
account:

```hcl
provider "aws" {
  alias   = "staging"
  region  = "us-east-1"
  profile = "staging"
}

variable "external_id_staging" {
  type      = string
  sensitive = true
}

module "versus_reader_staging" {
  source               = "git::https://github.com/VersusControl/versus-incident.git//scripts/aws/terraform/versus-reader?ref=dev"
  versus_principal_arn = var.versus_principal_arn
  external_id          = var.external_id_staging

  providers = {
    aws = aws.staging
  }
}

output "role_arn_staging" {
  value = module.versus_reader_staging.role_arn
}
```

Add `external_id_staging` to `terraform.tfvars`, run `terraform init` (for the
new module block), then `terraform apply`, and paste
`terraform output -raw role_arn_staging` into the panel.

## Troubleshooting

| What you see | Fix |
| --- | --- |
| **The Versus server has no AWS identity**, and **Continue** is greyed out | Give Versus an IAM role where it runs, restart it, and reload the page. |
| `terraform plan` says **versus_principal_arn must be the exact Versus IAM role ARN** | The value is not a role ARN, for example an account root or an IAM user. Copy the principal ARN from the panel. If it is not a role, run Versus with an IAM role first. |
| `terraform plan` says **external_id must be 16 to 1224 printable ASCII characters** | Copy the whole External ID from the panel, with no spaces. |
| **The role trust policy refused Versus** (AWS answered `AccessDenied` on `sts:AssumeRole`) | Check three things: `versus_principal_arn` is the exact ARN in the panel; `external_id` is the External ID this panel shows (opening the panel again makes a new one, so run `terraform apply` with the new value); the Versus principal has the `sts:AssumeRole` policy from [Before you start](#before-you-start). Then click **Check access** again. |
| **Trust policy does not allow this ExternalId** | The role trusts a different External ID. Put the one from the panel in `terraform.tfvars`, run `terraform apply`, then **Check access**. |
| **Role not found** | The ARN in the panel does not match `terraform output -raw role_arn`. Paste the output, or check you applied in the right account. |
| **Service access** shows every service as **Not checked: Role could not be assumed** | Nothing was read because the role was not assumed. Fix the error shown above the grid first, then **Check access** again. |
| A service shows **Denied** | Add the permission the panel names to `versus-reader`, then click **Recheck** on the account. |

## Remove

**1. Remove the account in Versus.** In **AWS > Settings**, click the bin icon
on the account, then **Remove**. Versus stops reading the account.

**2. Delete the role.** From the Terraform folder:

```bash
terraform destroy
```

Type `yes` when it asks. Expected output ends with
`Destroy complete! Resources: 3 destroyed.`

## Next

- Set accounts with `assume_role` in a config file instead: [AWS Configuration](/agent/aws/configuration).
- Learn each AWS page: [AWS Connector](/agent/connectors/aws).
