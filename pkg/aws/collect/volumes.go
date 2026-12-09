package collect

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// serviceVolumes reads the Region's EBS volumes that are attached to
// nothing, for the leftover rule.
const serviceVolumes = "ebs-volumes"

// maxVolumeReads bounds the detached volumes one run keeps per Region: the
// rest are named as a capped read. A real Kubernetes account left 501.
const maxVolumeReads = 1000

// volumeDetachWindow is how far back the stored changes are searched for a
// volume's detach time: past it, a volume counts by its creation time,
// which is older still.
const volumeDetachWindow = 8 * 24 * time.Hour

// csiClusterTag is the tag the EBS CSI driver puts on the volumes it
// creates; it does not name the cluster.
const csiClusterTag = "ebs.csi.aws.com/cluster"

// collectVolumes lists the Region's available (detached) EBS volumes, one
// filtered call per page, and keeps one record per volume: its size,
// encryption, creation and detach times, and the Kubernetes cluster its
// tags name. Nothing else of the volume is kept.
func collectVolumes(ctx context.Context, c *call) (result, error) {
	var out result
	api, err := ec2Client(c)
	if err != nil {
		return out, err
	}
	stored := c.storedSettings(ctx)
	detached := c.detachTimes(ctx)
	input := &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{{Name: aws.String("status"), Values: []string{"available"}}},
		MaxResults: aws.Int32(500)}
	read := 0
	for {
		page, err := api.DescribeVolumes(ctx, input)
		if err != nil {
			return out, err
		}
		for _, volume := range page.Volumes {
			id := aws.ToString(volume.VolumeId)
			if id == "" || volume.State != ec2types.VolumeStateAvailable {
				continue
			}
			if read >= maxVolumeReads {
				out.gaps = append(out.gaps, c.capGap("DescribeVolumes", read, 0))
				return out, nil
			}
			read++
			out.resources = append(out.resources, unchangedAnswer(c.volumeRecord(volume, detached[id]), stored))
		}
		if input.NextToken = page.NextToken; aws.ToString(input.NextToken) == "" {
			break
		}
		if read >= maxVolumeReads {
			// More pages remain past the cap.
			out.gaps = append(out.gaps, c.capGap("DescribeVolumes", read, 0))
			break
		}
	}
	return out, nil
}

// volumeRecord is the compact record of one detached volume.
func (c *call) volumeRecord(volume ec2types.Volume, detachedAt time.Time) model.Resource {
	id := aws.ToString(volume.VolumeId)
	record := c.settingRecord(model.ARN(c.partition, "ec2", c.unit.Region, c.unit.Account, "volume/"+id), "#available", id)
	record.Attributes[model.AttrID] = id
	record.Attributes[model.AttrSize] = strconv.Itoa(int(aws.ToInt32(volume.Size)))
	record.Attributes[model.AttrEncrypted] = yesNo(aws.ToBool(volume.Encrypted))
	if key := c.keyARN(aws.ToString(volume.KmsKeyId)); key != "" {
		record.Attributes[model.AttrKMSKey] = key
	}
	if created := aws.ToTime(volume.CreateTime); !created.IsZero() {
		record.Attributes[model.AttrCreatedAt] = created.UTC().Format(time.RFC3339)
	}
	if !detachedAt.IsZero() {
		record.Attributes[model.AttrDetachedAt] = detachedAt.UTC().Format(time.RFC3339)
	}
	tags := map[string]string{}
	for _, tag := range volume.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	if creator := volumeCreator(tags); creator != "" {
		record.Attributes[model.AttrCreatedBy] = creator
	}
	return record
}

// volumeCreator names what created a volume from its tag keys: the
// Kubernetes cluster a kubernetes.io/cluster/<name> tag owns it for (the
// first by name when several do), "kubernetes" for the CSI driver's tag
// with no cluster named, or "". Only keys are read: a tag value can be
// hidden by the tag allowlist.
func volumeCreator(tags map[string]string) string {
	var clusters []string
	for name, marker := range model.ParseClusterTags(model.ClusterTagAttribute(tags)) {
		if marker == model.ClusterOwned {
			clusters = append(clusters, name)
		}
	}
	if len(clusters) == 0 {
		for name := range model.ParseClusterTags(model.ClusterTagAttribute(tags)) {
			clusters = append(clusters, name)
		}
	}
	if len(clusters) > 0 {
		sort.Strings(clusters)
		return "cluster:" + clusters[0]
	}
	if _, ok := tags[csiClusterTag]; ok {
		return "kubernetes"
	}
	return ""
}

// detachTimes are the latest DetachVolume times of the Region's volumes in
// the stored CloudTrail changes of the last volumeDetachWindow, by volume
// ID. A read that fails or is cut short gives none, and each volume counts
// by its creation time.
func (c *call) detachTimes(ctx context.Context) map[string]time.Time {
	out := map[string]time.Time{}
	if c.changes == nil {
		return out
	}
	stored, err := c.changes(ctx, snapshot.Query{Account: c.unit.Account, Region: c.unit.Region}, c.now.Add(-volumeDetachWindow), c.now)
	if err != nil || stored.Truncated {
		return out
	}
	for _, change := range stored.Changes {
		if !strings.EqualFold(change.EventName, "DetachVolume") {
			continue
		}
		var values []string
		values = append(values, change.Resources...)
		values = append(values, change.Unresolved...)
		for _, value := range change.Fields {
			values = append(values, value)
		}
		for _, value := range values {
			id := value[strings.LastIndex(value, "/")+1:]
			if strings.HasPrefix(id, "vol-") && change.Time.After(out[id]) {
				out[id] = change.Time
			}
		}
	}
	return out
}
