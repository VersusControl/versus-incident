package collect

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// keyARN is the ARN of the KMS key a resource in the unit's Region names
// by ARN or ID; "" for none or an alias, which names no key by itself.
func (c *call) keyARN(value string) string { return c.keyARNIn(value, c.unit.Region) }

// keyARNIn is keyARN for a resource in region.
func (c *call) keyARNIn(value, region string) string {
	switch {
	case value == "", strings.HasPrefix(value, "alias/"), strings.Contains(value, ":alias/"):
		return ""
	case strings.HasPrefix(value, "arn:"):
		return value
	case region == "" || region == model.GlobalRegion:
		return ""
	}
	return model.ARN(c.partition, "kms", region, c.unit.Account, "key/"+value)
}

// bucketKey is the KMS key a bucket's default encryption names, or "".
func bucketKey(encryption *s3.GetBucketEncryptionOutput) string {
	if encryption == nil || encryption.ServerSideEncryptionConfiguration == nil {
		return ""
	}
	for _, rule := range encryption.ServerSideEncryptionConfiguration.Rules {
		if apply := rule.ApplyServerSideEncryptionByDefault; apply != nil && deref(apply.KMSMasterKeyID) != "" {
			return deref(apply.KMSMasterKeyID)
		}
	}
	return ""
}

// storedResources are the resources the unit's last read stored, by ARN.
func (c *call) storedResources(ctx context.Context) map[string]model.Resource {
	out := map[string]model.Resource{}
	if c.inventory == nil {
		return out
	}
	// Trails are left out of a query unless it asks for them.
	stored, err := c.inventory(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region, Service: c.unit.Service, Trails: true})
	if err != nil {
		return out
	}
	for _, resource := range stored.Resources {
		out[resource.ARN] = resource
	}
	return out
}

// seenOn reports whether a stored record was read on before: on now, or
// marked seen on.
func seenOn(record model.Resource, on bool) bool {
	return on || record.Attributes[model.AttrSeenOn] == "yes"
}
