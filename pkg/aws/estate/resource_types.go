package estate

import (
	"sort"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// ResourceType is one resource type and how many resources of it a read
// holds. Type is the value a type filter takes; Label is how the pages
// name it ("EC2 instance").
type ResourceType struct {
	Type  string `json:"type"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

// sharedTypeNames are the type names more than one service uses: a type
// filter keeps them apart by the service ("ecs:cluster", "eks:cluster").
var sharedTypeNames = map[string]bool{"cluster": true, "service": true}

// typeKey is the value a resource's type is listed and filtered by.
func typeKey(resource model.Resource) string {
	if sharedTypeNames[resource.Type] && resource.Service != "" {
		return resource.Service + ":" + resource.Type
	}
	return resource.Type
}

// typeLabels name the types the collectors read, by bare type or by
// "service:type" where the type alone is shared. The pages use the same
// words.
var typeLabels = map[string]string{
	"vpc":                        "VPC",
	"subnet":                     "Subnet",
	"nat-gateway":                "NAT gateway",
	"internet-gateway":           "Internet gateway",
	"network-interface":          "Network interface",
	"route-table":                "Route table",
	"security-group":             "Security group",
	"vpc-endpoint":               "VPC endpoint",
	"prefix-list":                "Prefix list",
	"transit-gateway":            "Transit gateway",
	"transit-gateway-attachment": "Transit gateway attachment",
	"resource-share":             "Resource share",
	"load-balancer":              "Load balancer",
	"loadbalancer":               "Load balancer",
	"target-group":               "Target group",
	"targetgroup":                "Target group",
	"instance":                   "EC2 instance",
	"volume":                     "EBS volume",
	"auto-scaling-group":         "Auto Scaling group",
	"function":                   "Lambda function",
	"ecs:cluster":                "ECS cluster",
	"eks:cluster":                "EKS cluster",
	"ecs:service":                "ECS service",
	"task-definition":            "Task definition",
	"node-group":                 "Node group",
	"db-instance":                "RDS instance",
	"db-cluster":                 "RDS cluster",
	"table":                      "DynamoDB table",
	"cache-cluster":              "ElastiCache cluster",
	"queue":                      "SQS queue",
	"topic":                      "SNS topic",
	"rule":                       "EventBridge rule",
	"event-bus":                  "Event bus",
	"state-machine":              "Step Functions state machine",
	"stream":                     "Kinesis stream",
	"rest-api":                   "API Gateway API",
	"bucket":                     "S3 bucket",
	"distribution":               "CloudFront distribution",
	"hosted-zone":                "Hosted zone",
	"dns-record":                 "DNS record",
	"health-check":               "Health check",
	"role":                       "IAM role",
	"user":                       "IAM user",
	"alarm":                      "Alarm",
	"composite-alarm":            "Composite alarm",
	"stack":                      "CloudFormation stack",
	"application":                "AppRegistry application",
	"repository":                 "ECR repository",
	"key":                        "KMS key",
	"organization":               "Organization",
}

// typeLabel names a type key: from the table, else the type in words
// with its first letter raised ("log-group" is "Log group").
func typeLabel(key string) string {
	if label, ok := typeLabels[key]; ok {
		return label
	}
	service, bare, shared := strings.Cut(key, ":")
	if !shared {
		bare, service = key, ""
	}
	words := strings.ReplaceAll(bare, "-", " ")
	if words == "" {
		return key
	}
	label := strings.ToUpper(words[:1]) + words[1:]
	if service != "" {
		label = strings.ToUpper(service) + " " + words
	}
	return label
}

// countTypes counts resources per type key, the most first, then by
// label.
func countTypes(counts map[string]int) []ResourceType {
	out := make([]ResourceType, 0, len(counts))
	for key, count := range counts {
		out = append(out, ResourceType{Type: key, Label: typeLabel(key), Count: count})
	}
	sort.Slice(out, func(left, right int) bool {
		if out[left].Count != out[right].Count {
			return out[left].Count > out[right].Count
		}
		if out[left].Label != out[right].Label {
			return out[left].Label < out[right].Label
		}
		return out[left].Type < out[right].Type
	})
	return out
}
