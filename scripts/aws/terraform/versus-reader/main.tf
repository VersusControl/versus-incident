terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Trust policy: only the Versus principal, and only with the shared ExternalId.
data "aws_iam_policy_document" "assume_role" {
  statement {
    sid     = "VersusPrincipalWithExternalId"
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = [var.versus_principal_arn]
    }

    condition {
      test     = "StringEquals"
      variable = "sts:ExternalId"
      values   = [var.external_id]
    }
  }
}

resource "aws_iam_role" "versus_reader" {
  name                 = "versus-reader"
  description          = "Versus metadata reader: Describe, List and configuration reads only, with explicit denies for data-plane and secret reads."
  max_session_duration = 3600
  assume_role_policy   = data.aws_iam_policy_document.assume_role.json

  tags = var.tags
}

# Metadata reads: the service catalog probes plus shared inventory helpers.
data "aws_iam_policy_document" "metadata_reads" {
  statement {
    sid    = "MetadataReads"
    effect = "Allow"

    resources = ["*"]

    actions = [
      # Certificate Manager: certificates and when they expire
      "acm:ListCertificates",
      "acm:DescribeCertificate",
      # Service Quotas: the VPC quotas compared with the inventory
      "servicequotas:GetServiceQuota",
      # Auto Scaling
      "autoscaling:Describe*",
      # AWS Health
      "health:Describe*",
      # CloudFormation
      "cloudformation:Describe*",
      "cloudformation:ListStackResources",
      # CloudFront
      "cloudfront:List*",
      # CloudTrail: event history, the trails that copy it and whether they are logging
      "cloudtrail:LookupEvents",
      "cloudtrail:DescribeTrails",
      "cloudtrail:GetEventSelectors",
      "cloudtrail:GetTrailStatus",
      # CloudWatch
      "cloudwatch:DescribeAlarms*",
      # AWS Config recorders
      "config:Describe*",
      # DynamoDB tables, never items
      "dynamodb:DescribeTable",
      "dynamodb:ListTables",
      # EC2 metadata only, and the entries of prefix lists security groups name
      "ec2:Describe*",
      "ec2:GetManagedPrefixListEntries",
      # ECR repositories, their policies and image metadata (describe, never pull)
      "ecr:Describe*",
      "ecr:GetRepositoryPolicy",
      # ECS
      "ecs:Describe*",
      "ecs:List*",
      # EKS
      "eks:Describe*",
      "eks:List*",
      # ElastiCache
      "elasticache:Describe*",
      # Elastic Load Balancing v2
      "elasticloadbalancing:Describe*",
      # EventBridge
      "events:Describe*",
      "events:List*",
      # GuardDuty, Inspector and IAM Access Analyzer findings: reading is free and never turns a service on
      "access-analyzer:ListAnalyzers",
      "access-analyzer:ListFindings",
      "guardduty:GetDetector",
      "guardduty:GetFindings",
      "guardduty:ListDetectors",
      "guardduty:ListFindings",
      "inspector2:BatchGetAccountStatus",
      "inspector2:ListFindings",
      # IAM roles; a role's policies are read only to judge whether it is an administrator, never kept
      "iam:GetCredentialReport",
      "iam:GetPolicy",
      "iam:GetPolicyVersion",
      "iam:GetRole",
      "iam:GetRolePolicy",
      "iam:GetUserPolicy",
      "iam:List*",
      # Kinesis
      "kinesis:Describe*",
      "kinesis:List*",
      # KMS keys and key policies, never key material
      "kms:DescribeKey",
      "kms:GetKeyPolicy",
      "kms:ListKeys",
      # Lambda configuration, without function code
      "lambda:GetFunctionConfiguration",
      "lambda:List*",
      # Organizations: the organization and its management account only
      "organizations:DescribeOrganization",
      # RAM resource shares
      "ram:GetResourceShareAssociations",
      "ram:ListResources",
      # RDS
      "rds:Describe*",
      # Route 53
      "route53:GetHealthCheckStatus",
      "route53:List*",
      # S3 bucket metadata and security flags, never objects
      "s3:GetAccountPublicAccessBlock",
      "s3:GetBucketAcl",
      "s3:GetBucketLocation",
      "s3:GetBucketPolicy",
      "s3:GetBucketPolicyStatus",
      "s3:GetBucketPublicAccessBlock",
      "s3:GetBucketWebsite",
      "s3:GetEncryptionConfiguration",
      "s3:ListAllMyBuckets",
      # SNS
      "sns:GetTopicAttributes",
      "sns:List*",
      # SQS
      "sqs:GetQueueAttributes",
      "sqs:List*",
      # Step Functions
      "states:Describe*",
      "states:List*",
      # Shared inventory helpers
      "resource-explorer-2:Search",
      "servicecatalog:ListApplications",
      "servicecatalog:ListAssociatedResources",
      "tag:GetResources",
    ]
  }

  # API Gateway authorises reads by path, so the GET is limited to the paths
  # the collectors read: REST APIs and their resources, HTTP and WebSocket
  # APIs and their routes. API keys and stage variables are not on them.
  statement {
    sid    = "ApiGatewayReads"
    effect = "Allow"

    actions = ["apigateway:GET"]

    resources = [
      "arn:aws:apigateway:*::/restapis",
      "arn:aws:apigateway:*::/restapis/*/resources*",
      "arn:aws:apigateway:*::/apis",
      "arn:aws:apigateway:*::/apis/*/routes*",
    ]
  }
}

resource "aws_iam_role_policy" "metadata_reads" {
  name   = "versus-reader-metadata-reads"
  role   = aws_iam_role.versus_reader.id
  policy = data.aws_iam_policy_document.metadata_reads.json
}

# Optional data: cost, posture and check reads that are off by default.
data "aws_iam_policy_document" "optional_data" {
  statement {
    sid    = "OptionalDataReads"
    effect = "Allow"

    resources = ["*"]

    actions = [
      # Cost Explorer, billed per request by AWS
      "ce:GetCostAndUsage",
      "ce:GetCostAndUsageWithResources",
      "ce:GetCostForecast",
      "ce:GetSavingsPlansCoverage",
      # Cost Explorer, free
      "ce:ListCostAllocationTags",
      # AWS Budgets definitions, read-only
      "budgets:ViewBudget",
      # Rightsizing and idle advice
      "cost-optimization-hub:ListRecommendations",
      "compute-optimizer:GetEC2InstanceRecommendations",
      # Security Hub findings
      "securityhub:GetFindings",
      "securityhub:ListFindingAggregators",
      # AWS Config advanced query
      "config:SelectResourceConfig",
      # Trusted Advisor checks
      "trustedadvisor:Describe*",
      # Asks IAM to build the credential report when none is recent; it
      # changes no identity, key or policy
      "iam:GenerateCredentialReport",
    ]
  }
}

resource "aws_iam_role_policy" "optional_data" {
  count = var.optional_data ? 1 : 0

  name   = "versus-reader-optional-data"
  role   = aws_iam_role.versus_reader.id
  policy = data.aws_iam_policy_document.optional_data.json
}

# Explicit denies: data-plane, secret and log-body reads, and every billing
# account, invoice, payment, tax and account settings API, stay out even if a
# managed policy is later attached with a broader allow.
data "aws_iam_policy_document" "deny_reads" {
  statement {
    sid    = "DenyDataPlaneAndSecretReads"
    effect = "Deny"

    resources = ["*"]

    actions = [
      "s3:GetObject",
      "secretsmanager:GetSecretValue",
      "ssm:GetParameter*",
      "kms:Decrypt",
      "dynamodb:GetItem",
      "dynamodb:Query",
      "dynamodb:Scan",
      "lambda:GetFunction",
      "ec2:GetConsoleOutput",
      "logs:GetLogEvents",
    ]
  }

  statement {
    sid    = "DenyBillingAccountSurfaces"
    effect = "Deny"

    resources = ["*"]

    actions = [
      "account:*",
      "aws-portal:*",
      "billing:*",
      "consolidatedbilling:*",
      "invoicing:*",
      "payments:*",
      "purchase-orders:*",
      "tax:*",
    ]
  }
}

resource "aws_iam_role_policy" "deny_reads" {
  name   = "versus-reader-deny-reads"
  role   = aws_iam_role.versus_reader.id
  policy = data.aws_iam_policy_document.deny_reads.json
}
