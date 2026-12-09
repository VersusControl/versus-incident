package issues

// labelsInput names the account labels a rule reads (readsLabels) among
// the inputs in words.
const labelsInput = "labels"

// inputNames are the rule inputs in words, each a noun phrase that reads
// after "needs": the unit service a rule reads, by its ID.
var inputNames = map[string]string{
	labelsInput:         "the account labels",
	"access-analyzer":   "the IAM Access Analyzer findings",
	"acm":               "the certificate list",
	"api-gateway-auth":  "the API authorization settings",
	"cloudformation":    "the CloudFormation stacks",
	"cloudtrail":        "the CloudTrail change feed",
	"config":            "the AWS Config recorders",
	"credential-report": "the IAM credential report",
	"ebs-volumes":       "the EBS volumes",
	"ec2":               "the EC2 instances",
	"ecr":               "the ECR repositories",
	"ecs":               "the ECS services",
	"eks":               "the EKS clusters",
	"eks-insights":      "the EKS cluster insights",
	"elb-listeners":     "the load balancer listeners",
	"elbv2":             "the load balancers",
	"finops":            "the FinOps recommendations",
	"guardduty":         "the GuardDuty findings",
	"iam":               "the IAM roles",
	"kms":               "the KMS keys",
	"inspector":         "the Inspector findings",
	"lambda":            "the Lambda functions",
	"lambda-urls":       "the function URL settings",
	"network-acls":      "the network ACLs",
	"public-images":     "the public snapshot and image lists",
	"rds":               "the RDS databases",
	"rds-events":        "the database events",
	"rds-snapshots":     "the database snapshot sharing",
	"role-use":          "the role last-use times",
	"s3":                "the S3 buckets",
	"s3-policy":         "the bucket policies",
	"security-hub":      "the Security Hub controls",
	"service-quotas":    "the service quotas",
	"support-dates":     "the end-of-support dates",
	"trails":            "the CloudTrail trails",
	"vpc":               "the VPC network",
}

// InputName is a rule input in words, as a noun phrase ("the IAM
// credential report"). An input with no words of its own reads as its
// read ("the trails read").
func InputName(service string) string {
	if name, ok := inputNames[service]; ok {
		return name
	}
	return "the " + service + " read"
}
