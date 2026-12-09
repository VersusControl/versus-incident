package model

import (
	"net/url"
	"strconv"
	"time"
)

// Account facts are values a rule compares inventory against that are not
// resources: a quota's applied value, a version's support dates. They are
// stored as health items with no resource and status ok, so the topology,
// grouping and counts never see them; Ref holds the fact, encoded.

// QuotaFact is the applied value of one Service Quotas quota in a Region.
type QuotaFact struct {
	// Service and Code name the quota ("vpc", "L-F678F1CE").
	Service string
	Code    string
	// Name is AWS's name for it ("VPCs per Region").
	Name  string
	Value int
}

// Health stores the fact as a health item of the account in region.
func (fact QuotaFact) Health(account, region string) Health {
	ref := url.Values{"service": {fact.Service}, "code": {fact.Code}, "value": {strconv.Itoa(fact.Value)}}
	return Health{Account: account, Region: region, Source: SourceServiceQuota, Status: HealthOK,
		Summary: fact.Name, Ref: ref.Encode()}
}

// QuotaFactOf reads a quota fact back; ok is false for any other item.
func QuotaFactOf(item Health) (QuotaFact, bool) {
	if item.Source != SourceServiceQuota {
		return QuotaFact{}, false
	}
	values, err := url.ParseQuery(item.Ref)
	if err != nil {
		return QuotaFact{}, false
	}
	value, err := strconv.Atoi(values.Get("value"))
	if err != nil || values.Get("code") == "" {
		return QuotaFact{}, false
	}
	return QuotaFact{Service: values.Get("service"), Code: values.Get("code"), Name: item.Summary, Value: value}, true
}

// SupportFact is when AWS stops supporting one major version of an engine
// in a Region. Engine is the RDS engine ("postgres", "aurora-mysql") or
// "kubernetes" for EKS. A zero time is not published.
type SupportFact struct {
	Engine  string
	Version string
	// StandardEnds is the end of standard support; ExtendedEnds the end of
	// paid extended support, when AWS offers it.
	StandardEnds time.Time
	ExtendedEnds time.Time
}

const factDay = "2006-01-02"

// Health stores the fact as a health item of the account in region.
func (fact SupportFact) Health(account, region string) Health {
	ref := url.Values{"engine": {fact.Engine}, "version": {fact.Version}}
	if !fact.StandardEnds.IsZero() {
		ref.Set("standard", fact.StandardEnds.UTC().Format(factDay))
	}
	if !fact.ExtendedEnds.IsZero() {
		ref.Set("extended", fact.ExtendedEnds.UTC().Format(factDay))
	}
	return Health{Account: account, Region: region, Source: SourceSupportDates, Status: HealthOK,
		Summary: fact.Engine + " " + fact.Version, Ref: ref.Encode()}
}

// SupportFactOf reads a support fact back; ok is false for any other item.
func SupportFactOf(item Health) (SupportFact, bool) {
	if item.Source != SourceSupportDates {
		return SupportFact{}, false
	}
	values, err := url.ParseQuery(item.Ref)
	if err != nil || values.Get("engine") == "" || values.Get("version") == "" {
		return SupportFact{}, false
	}
	fact := SupportFact{Engine: values.Get("engine"), Version: values.Get("version")}
	if day, err := time.Parse(factDay, values.Get("standard")); err == nil {
		fact.StandardEnds = day
	}
	if day, err := time.Parse(factDay, values.Get("extended")); err == nil {
		fact.ExtendedEnds = day
	}
	return fact, true
}

// Classes of a database event the database-events unit keeps.
const (
	// DatabaseEventUnplanned: nothing planned explains it, and CloudTrail
	// for the hour before it was read and settled.
	DatabaseEventUnplanned = "unplanned"
	// DatabaseEventUnproven: nothing in RDS's own events explains it, and
	// CloudTrail could not show whether a user did (denied, off, capped,
	// or still unsettled two hours later).
	DatabaseEventUnproven = "unproven"
)

// DatabaseEventFact is the newest event of one kind (failover, restart,
// low_storage) on one database in the last day, and its class. It is a
// health item on the database, so the topology shows it there.
type DatabaseEventFact struct {
	Kind  string
	Class string
	At    time.Time
}

// Health stores the fact as a health item on the database arn.
func (fact DatabaseEventFact) Health(account, region, arn, summary string) Health {
	status := HealthCritical
	if fact.Class == DatabaseEventUnproven {
		status = HealthWarning
	}
	ref := url.Values{"kind": {fact.Kind}, "class": {fact.Class}}
	return Health{Resource: arn, Account: account, Region: region, Source: SourceDatabaseEvent, Status: status,
		Summary: summary, Since: fact.At.UTC(), Ref: ref.Encode()}
}

// DatabaseEventFactOf reads a database event fact back; ok is false for
// any other item.
func DatabaseEventFactOf(item Health) (DatabaseEventFact, bool) {
	if item.Source != SourceDatabaseEvent || item.Resource == "" {
		return DatabaseEventFact{}, false
	}
	values, err := url.ParseQuery(item.Ref)
	if err != nil || values.Get("kind") == "" || values.Get("class") == "" {
		return DatabaseEventFact{}, false
	}
	return DatabaseEventFact{Kind: values.Get("kind"), Class: values.Get("class"), At: item.Since}, true
}
