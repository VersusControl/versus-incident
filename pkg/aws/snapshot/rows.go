package snapshot

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/storage"
)

// The inventory tables key rows by the unit that holds them. A resource,
// health signal or flag keeps the fields the tables do not query in its
// detail document, so a read returns exactly what was committed.

type resourceDetail struct {
	Service   string `json:"service"`
	Region    string `json:"region"`
	AppSource string `json:"app_source,omitempty"`
	AppTag    string `json:"app_tag,omitempty"`
}

type regionDetail struct {
	Region string `json:"region"`
}

func storageUnit(unit model.Unit) storage.AWSUnit {
	return storage.AWSUnit{Account: unit.Account, Region: unit.Region, Service: unit.Service}
}

func modelUnit(unit storage.AWSUnit) model.Unit {
	return model.Unit{Account: unit.Account, Region: unit.Region, Service: unit.Service}
}

func marshalDetail(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return data
}

func resourceRow(resource model.Resource) storage.AWSResource {
	relations := make([]storage.AWSRelation, 0, len(resource.Relations))
	for _, relation := range resource.Relations {
		// A configured relation is stored without its kind, the form rows
		// had before kinds existed, so an unchanged resource keeps the same
		// row bytes across the upgrade.
		kind := string(relation.Kind)
		if relation.Kind == model.RelationConfigured {
			kind = ""
		}
		relations = append(relations, storage.AWSRelation{Type: string(relation.Type), Target: relation.Target, Kind: kind,
			Source: relation.Source, Access: relation.Access, Pattern: relation.Pattern, Count: relation.Count})
	}
	return storage.AWSResource{
		ARN: resource.ARN, Type: resource.Type, App: resource.App, Name: resource.Name, State: resource.State,
		Tags: resource.Tags, Relations: relations, Attributes: resource.Attributes,
		Detail: marshalDetail(resourceDetail{Service: resource.Service, Region: resource.Region, AppSource: resource.AppSource, AppTag: resource.AppTag}),
	}
}

func resourceOf(row storage.AWSResource) model.Resource {
	var detail resourceDetail
	_ = json.Unmarshal(row.Detail, &detail)
	resource := model.Resource{
		ARN: row.ARN, Service: detail.Service, Type: row.Type, Account: row.Account, Region: detail.Region,
		App: row.App, AppSource: detail.AppSource, AppTag: detail.AppTag, Name: row.Name, State: row.State, Tags: row.Tags, Attributes: row.Attributes,
	}
	for _, relation := range row.Relations {
		resource.Relations = append(resource.Relations, relationOf(relation))
	}
	return resource
}

// relationOf reads one stored relation. A row stored before relation kinds
// existed has no kind and reads as configured.
func relationOf(row storage.AWSRelation) model.Relation {
	kind := model.RelationKind(row.Kind)
	if kind == "" {
		kind = model.RelationConfigured
	}
	return model.Relation{Type: model.RelationType(row.Type), Target: row.Target, Kind: kind, Source: row.Source,
		Access: row.Access, Pattern: row.Pattern, Count: row.Count}
}

func healthRow(item model.Health) storage.AWSHealth {
	return storage.AWSHealth{
		ARN: item.Resource, Kind: item.Source, Ref: item.Ref, State: string(item.Status), Summary: item.Summary,
		Since: item.Since, Children: item.Children, Detail: marshalDetail(regionDetail{Region: item.Region}),
	}
}

func healthOf(row storage.AWSHealth) model.Health {
	var detail regionDetail
	_ = json.Unmarshal(row.Detail, &detail)
	return model.Health{
		Resource: row.ARN, Account: row.Account, Region: detail.Region, Source: row.Kind, Status: model.HealthStatus(row.State),
		Summary: row.Summary, Since: row.Since, Ref: row.Ref, Children: row.Children,
	}
}

func flagRow(flag model.SecurityFlag) storage.AWSSecurityFlag {
	return storage.AWSSecurityFlag{ARN: flag.Resource, Flag: string(flag.Kind), Summary: flag.Summary, Detail: marshalDetail(regionDetail{Region: flag.Region})}
}

func flagOf(row storage.AWSSecurityFlag) model.SecurityFlag {
	var detail regionDetail
	_ = json.Unmarshal(row.Detail, &detail)
	return model.SecurityFlag{Resource: row.ARN, Account: row.Account, Region: detail.Region, Kind: model.SecurityFlagKind(row.Flag), Summary: row.Summary}
}

// changeDetail is the stored change with its resources' folded keys, which
// the resource filter matches as well as the ARNs themselves.
type changeDetail struct {
	model.Change
	ResourceKeys []string `json:"resource_keys,omitempty"`
}

// changeRow stores the whole change as its detail; the columns carry what
// reads filter on.
func changeRow(region string, change model.Change) storage.AWSChange {
	row := storage.AWSChange{
		EventID: change.ID, Account: change.Account, Region: region, Service: change.Service, EventTime: change.Time,
		EventName: change.EventName, ActorClass: string(change.Actor.Class), Actor: change.Actor.PrincipalARN,
		Summary: change.Summary, Fields: change.Fields, Detail: marshalDetail(changeDetail{Change: change, ResourceKeys: changes.ResourceKeys(change.Resources)}),
		ErrorCode: change.ErrorCode, Template: change.Template, SessionClass: change.Actor.SessionClass, Via: change.Actor.Via,
	}
	if len(change.Resources) > 0 {
		row.ResourceARN = change.Resources[0]
	}
	if strings.Contains(change.Actor.PrincipalARN, changes.MaskedEmail) {
		// The feed thins a masked caller's failed attempts by its keyed
		// hash. With no key loaded the callers share one keep, which the
		// rules read as uncounted.
		row.ActorKey, row.ActorMasked = change.Actor.Key, true
	}
	return row
}

func changeOf(row storage.AWSChange) (model.Change, bool) {
	var change model.Change
	if json.Unmarshal(row.Detail, &change) != nil || change.ID != row.EventID {
		return model.Change{}, false
	}
	return change, true
}

func encodeGaps(gaps []model.Gap) json.RawMessage {
	if len(gaps) == 0 {
		return nil
	}
	return marshalDetail(gaps)
}

// readNothingMark is the entry a stored coverage document carries for a
// commit that asked AWS nothing. It is the store's own encoding of
// Generation.ReadNothing: reads turn it back into UnitStatus.ReadNothing
// and never return it as a gap.
const readNothingMark model.GapReason = "read_nothing"

// encodeDetail is the stored coverage document of a commit: its detail
// gaps, plus the mark when the commit asked AWS nothing.
func encodeDetail(gaps []model.Gap, readNothing bool) json.RawMessage {
	if readNothing {
		gaps = append(append([]model.Gap(nil), gaps...), model.Gap{Reason: readNothingMark})
	}
	return encodeGaps(gaps)
}

// decodeGaps reads a stored coverage document. An empty document means no
// gaps; a document that cannot be decoded is an error, never an empty list,
// because a gap is never rendered as zero. The read-nothing mark is not a
// gap and is left out.
func decodeGaps(data json.RawMessage) ([]model.Gap, error) {
	gaps, _, err := decodeDetail(data)
	return gaps, err
}

// decodeDetail reads a stored coverage document into its gaps and whether
// the commit asked AWS nothing.
func decodeDetail(data json.RawMessage) ([]model.Gap, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}
	var gaps []model.Gap
	if err := json.Unmarshal(data, &gaps); err != nil {
		return nil, false, err
	}
	readNothing := false
	kept := gaps[:0]
	for _, gap := range gaps {
		if gap.Reason == readNothingMark {
			readNothing = true
			continue
		}
		kept = append(kept, gap)
	}
	if len(kept) == 0 {
		return nil, readNothing, nil
	}
	return kept, readNothing, nil
}

// unreadableGaps represents a stored coverage document the store cannot
// decode the way a denied read is represented: the unit's own data is named
// as denied rather than read as an absence of gaps.
func unreadableGaps(unit model.Unit, lastGoodAt time.Time) []model.Gap {
	return []model.Gap{{Account: unit.Account, Region: unit.Region, Service: unit.Service, Reason: model.GapDenied, LastGoodAt: lastGoodAt}}
}

// generationGaps is the committed detail of one unit's generation and
// whether that commit asked AWS nothing. An unreadable document becomes a
// denied gap; it is never silently dropped.
func generationGaps(unit storage.AWSUnitStatus) ([]model.Gap, bool) {
	if unit.Generation == nil {
		return nil, false
	}
	gaps, readNothing, err := decodeDetail(unit.Generation.Gaps)
	if err != nil {
		// Whether the commit read AWS is unknown too: it is not counted
		// as a read.
		return unreadableGaps(modelUnit(unit.Unit), unit.Generation.CommittedAt), true
	}
	return gaps, readNothing
}

// syncOf reads a unit's sync state and reports whether its coverage
// document was readable. An unreadable document marks the state failed; the
// caller names the denied gap with the unit it belongs to.
func syncOf(state storage.AWSSyncState) (model.SyncState, bool) {
	gaps, err := decodeGaps(state.Gaps)
	if err != nil {
		return model.SyncState{State: model.SyncFailed, LastGoodAt: state.LastGoodAt, AttemptedAt: state.AttemptedAt, ErrorCode: state.ErrorCode}, false
	}
	return model.SyncState{State: model.SyncStatus(state.State), LastGoodAt: state.LastGoodAt, AttemptedAt: state.AttemptedAt, ErrorCode: state.ErrorCode, Gaps: gaps,
		NotSet: state.NotSet}, true
}

// storeError maps the tables' errors onto the package's own.
func storeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrAWSInventoryFenced):
		return ErrPurged
	case errors.Is(err, storage.ErrInvalidAWSInventory):
		return ErrInvalidCandidate
	case errors.Is(err, storage.ErrAWSGenerationMoved):
		return ErrGenerationMoved
	}
	return err
}
