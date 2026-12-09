package fakeaws

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The world's answers to the reliability check reads: one attached ACM
// certificate far from expiry, the three VPC quotas at their defaults, no
// EKS insight in error, and support dates for the RDS and Kubernetes
// versions the world and the estate run, relative to the server's clock so
// every version in use stays supported.

func init() {
	for operation, handler := range map[string]worldHandler{
		"acm:ListCertificates":              (*Server).worldCertificates,
		"acm:DescribeCertificate":           (*Server).worldCertificate,
		"servicequotas:GetServiceQuota":     (*Server).worldServiceQuota,
		"eks:ListInsights":                  (*Server).worldInsights,
		"eks:DescribeInsight":               (*Server).worldInsight,
		"eks:DescribeClusterVersions":       (*Server).worldClusterVersions,
		"rds:DescribeDBMajorEngineVersions": (*Server).worldMajorEngineVersions,
	} {
		worldHandlers[operation] = handler
	}
}

// The world's certificates: a managed RSA certificate far from expiry, and
// an imported ECDSA certificate on the load balancer with 20 days left.
// ACM lists an ECDSA certificate only when the request asks for its key
// type, as AWS does.
const (
	WorldCertificateID         = "0e0e0e0e-0000-4000-8000-0000000000c1"
	WorldImportedCertificateID = "0e0e0e0e-0000-4000-8000-0000000000c2"
)

type worldCert struct {
	id, domain, kind, key string
	left                  time.Duration
}

var worldCerts = []worldCert{
	{id: WorldCertificateID, domain: "shop.example.com", kind: "AMAZON_ISSUED", key: "RSA_2048", left: days(200)},
	{id: WorldImportedCertificateID, domain: "legacy.example.com", kind: "IMPORTED", key: "EC_prime256v1", left: days(20)},
}

func (s *Server) worldCertificates(writer http.ResponseWriter, request awsRequest, w world) {
	keyTypes := map[string]bool{"RSA_1024": true, "RSA_2048": true}
	if includes, ok := jsonBody(request)["Includes"].(map[string]any); ok {
		if types, ok := includes["keyTypes"].([]any); ok {
			keyTypes = map[string]bool{}
			for _, value := range types {
				if key, ok := value.(string); ok {
					keyTypes[key] = true
				}
			}
		}
	}
	summaries := []any{}
	for _, cert := range worldCerts {
		if !keyTypes[cert.key] {
			continue
		}
		summaries = append(summaries, map[string]any{
			"CertificateArn": w.arn("acm", "certificate/"+cert.id), "DomainName": cert.domain, "Status": "ISSUED", "Type": cert.kind,
			"InUse": true, "KeyAlgorithm": strings.ReplaceAll(cert.key, "_", "-"), "NotAfter": epochSeconds(w.start.Add(cert.left)),
			"NotBefore": epochSeconds(w.start.Add(cert.left - days(395))),
		})
	}
	writeJSONBody(writer, mustJSON(map[string]any{"CertificateSummaryList": summaries}))
}

func (s *Server) worldCertificate(writer http.ResponseWriter, request awsRequest, w world) {
	arn := jsonString(jsonBody(request), "CertificateArn")
	for _, cert := range worldCerts {
		if arn != w.arn("acm", "certificate/"+cert.id) {
			continue
		}
		detail := map[string]any{"CertificateArn": arn, "DomainName": cert.domain, "Status": "ISSUED", "Type": cert.kind,
			"InUseBy": []string{w.loadBalancerARN()}, "NotAfter": epochSeconds(w.start.Add(cert.left))}
		if cert.kind == "AMAZON_ISSUED" {
			detail["RenewalEligibility"] = "ELIGIBLE"
			detail["RenewalSummary"] = map[string]any{"RenewalStatus": "PENDING_AUTO_RENEWAL"}
		}
		writeJSONBody(writer, mustJSON(map[string]any{"Certificate": detail}))
		return
	}
	writeErrorFor(writer, request, http.StatusBadRequest, "ResourceNotFoundException", "Could not find certificate "+arn+".")
}

// SetDBEvents makes the world's database report, over the last day,
// backups routine backup events and notices storage modifications
// (configuration changes) and, with incident, a maintenance patch five
// hours ago with the restart it caused, and a failover 50 minutes ago with
// a restart two minutes after it. Zero, zero and false, the default,
// reports nothing.
func (s *Server) SetDBEvents(backups, notices int, incident bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbBackups, s.dbNotices, s.dbIncident = backups, notices, incident
}

// SetDBCluster makes the world's database versus-db a member of an Aurora
// cluster of that name in every Region, and the cluster a member of the
// global database global when it is set; an empty name, the default,
// serves no cluster.
func (s *Server) SetDBCluster(name, global string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbCluster, s.dbGlobal = name, global
}

// SetDBFleet adds a fleet of databases (fleet-db-001 ...) to the world's
// events: over the last three days each has a backup a day and perDay
// storage autoscaling changes a day, spread evenly, as a fleet of that
// size shows. Zero databases, the default, adds none.
func (s *Server) SetDBFleet(databases, perDay int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbFleet, s.dbFleetPerDay = databases, perDay
}

// requestedCategories are the event categories a DescribeEvents request
// filters on; nil when it filters on none.
func requestedCategories(request awsRequest) map[string]bool {
	var out map[string]bool
	for key, values := range request.params {
		if !strings.HasPrefix(key, "EventCategories.") {
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		for _, value := range values {
			out[value] = true
		}
	}
	return out
}

// dbEvent is one RDS event the fake serves.
type dbEvent struct {
	source, sourceType, arn string
	message                 string
	categories              []string
	at                      time.Time
}

// writeDBEvents answers DescribeEvents as RDS does: the events between
// StartTime and EndTime (the last hour when neither is given), in the
// categories the request asks for, oldest first, in pages of 100.
func writeDBEvents(writer http.ResponseWriter, request awsRequest, now time.Time, events []dbEvent) {
	categories := requestedCategories(request)
	since, err := time.Parse(time.RFC3339, request.params.Get("StartTime"))
	if err != nil {
		since = now.Add(-time.Hour)
	}
	until, err := time.Parse(time.RFC3339, request.params.Get("EndTime"))
	if err != nil {
		until = now.Add(time.Minute)
	}
	var kept []dbEvent
	for _, event := range events {
		wanted := categories == nil
		for _, category := range event.categories {
			wanted = wanted || categories[category]
		}
		if wanted && !event.at.Before(since) && event.at.Before(until) {
			kept = append(kept, event)
		}
	}
	sort.SliceStable(kept, func(left, right int) bool { return kept[left].at.Before(kept[right].at) })
	start, _ := strconv.Atoi(request.params.Get("Marker"))
	start = min(start, len(kept))
	end := min(start+serverPageSize, len(kept))
	var members strings.Builder
	for _, item := range kept[start:end] {
		members.WriteString("<Event>")
		members.WriteString(xmlText("SourceIdentifier", item.source))
		members.WriteString(xmlText("SourceType", item.sourceType))
		members.WriteString(xmlText("Message", item.message))
		members.WriteString("<EventCategories>")
		for _, category := range item.categories {
			members.WriteString(xmlText("EventCategory", category))
		}
		members.WriteString("</EventCategories>")
		members.WriteString(xmlText("Date", iso(item.at)))
		members.WriteString(xmlText("SourceArn", item.arn))
		members.WriteString("</Event>")
	}
	inner := "<Events>" + members.String() + "</Events>"
	if end < len(kept) {
		inner += xmlText("Marker", strconv.Itoa(end))
	}
	writeQuery(writer, "DescribeEvents", inner)
}

func (s *Server) worldDBEvents(writer http.ResponseWriter, request awsRequest, w world) {
	s.mu.Lock()
	backups, notices, incident, fleet, perDay := s.dbBackups, s.dbNotices, s.dbIncident, s.dbFleet, s.dbFleetPerDay
	s.mu.Unlock()
	arn := w.arn("rds", "db:versus-db")
	event := func(message, category string, at time.Time) dbEvent {
		return dbEvent{source: "versus-db", sourceType: "db-instance", arn: arn, message: message, categories: []string{category}, at: at}
	}
	var events []dbEvent
	for index := range backups {
		events = append(events, event("Finished DB Instance backup", "backup", w.now.Add(-23*time.Hour+time.Duration(index)*time.Second)))
	}
	for index := range notices {
		events = append(events, event("Finished applying modification to allocated storage.", "configuration change",
			w.now.Add(-22*time.Hour+time.Duration(index)*time.Second)))
	}
	if incident {
		events = append(events,
			event("Applying off-line patches to DB instance.", "maintenance", w.now.Add(-5*time.Hour)),
			event("DB instance restarted.", "availability", w.now.Add(-5*time.Hour+10*time.Minute)),
			event("Multi-AZ instance failover started.", "failover", w.now.Add(-50*time.Minute)),
			event("DB instance restarted.", "availability", w.now.Add(-48*time.Minute)))
	}
	for index := range fleet {
		name := fmt.Sprintf("fleet-db-%03d", index+1)
		fleetARN := w.arn("rds", "db:"+name)
		for day := range 3 {
			base := w.now.Add(-time.Duration(day+1)*24*time.Hour + time.Duration(index)*time.Minute)
			events = append(events, dbEvent{source: name, sourceType: "db-instance", arn: fleetARN, message: "Finished DB Instance backup",
				categories: []string{"backup"}, at: base})
			for change := range perDay {
				events = append(events, dbEvent{source: name, sourceType: "db-instance", arn: fleetARN,
					message: "Finished applying autoscaling-initiated modification to allocated storage.", categories: []string{"configuration change"},
					at: base.Add(time.Duration(change) * 24 * time.Hour / time.Duration(max(perDay, 1)))})
			}
		}
	}
	writeDBEvents(writer, request, w.now, events)
}

// worldQuotas are the applied values of the VPC quotas: AWS's defaults.
var worldQuotas = map[string]struct {
	name  string
	value float64
}{
	"vpc/L-F678F1CE": {"VPCs per Region", 5},
	"vpc/L-A4707A72": {"Internet gateways per Region", 5},
	"vpc/L-E79EC296": {"VPC security groups per Region", 2500},
}

func (s *Server) worldServiceQuota(writer http.ResponseWriter, request awsRequest, w world) {
	body := jsonBody(request)
	service, code := jsonString(body, "ServiceCode"), jsonString(body, "QuotaCode")
	quota, ok := worldQuotas[service+"/"+code]
	if !ok {
		writeErrorFor(writer, request, http.StatusBadRequest, "NoSuchResourceException", "The request failed because the specified service quota does not exist.")
		return
	}
	writeJSONBody(writer, mustJSON(map[string]any{"Quota": map[string]any{
		"ServiceCode": service, "QuotaCode": code, "QuotaName": quota.name, "Value": quota.value, "Unit": "None",
		"QuotaArn": "arn:aws:servicequotas:" + w.region + ":" + w.account + ":" + service + "/" + code, "Adjustable": true, "GlobalQuota": false,
	}}))
}

func (s *Server) worldInsights(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, `{"insights":[]}`)
}

func (s *Server) worldInsight(writer http.ResponseWriter, request awsRequest, _ world) {
	writeErrorFor(writer, request, http.StatusNotFound, "ResourceNotFoundException", "The specified insight could not be found.")
}

// worldClusterVersions: Kubernetes 1.28 left standard support 40 days ago;
// each later minor version stays supported 120 days longer, so 1.30 and
// 1.31, the versions the world and the estate run, are supported for
// another 200 and 320 days.
func (s *Server) worldClusterVersions(writer http.ResponseWriter, _ awsRequest, w world) {
	versions := []any{}
	for minor := 28; minor <= 34; minor++ {
		standard := w.start.Add(days(200 + (minor-30)*120)).Truncate(days(1))
		versions = append(versions, map[string]any{
			"clusterType": "eks", "clusterVersion": "1." + strconv.Itoa(minor), "versionStatus": "STANDARD_SUPPORT", "status": "STANDARD_SUPPORT",
			"releaseDate": epochSeconds(standard.Add(-days(420))), "endOfStandardSupportDate": epochSeconds(standard),
			"endOfExtendedSupportDate": epochSeconds(standard.Add(days(365))),
		})
	}
	writeRESTJSONBody(writer, mustJSON(map[string]any{"clusterVersions": versions}))
}

// worldEngineSupport is when standard support of each RDS major version ends,
// in days from now; extended support runs three years past it.
var worldEngineSupport = []struct {
	engine, version string
	days            int
}{
	{"postgres", "12", -200}, {"postgres", "13", 60}, {"postgres", "14", 300}, {"postgres", "15", 700}, {"postgres", "16", 1100},
	{"mysql", "5.7", -400}, {"mysql", "8.0", 400},
	{"aurora-postgresql", "13", 60}, {"aurora-postgresql", "16", 1100},
	{"aurora-mysql", "2", -400}, {"aurora-mysql", "3", 600},
}

func (s *Server) worldMajorEngineVersions(writer http.ResponseWriter, _ awsRequest, w world) {
	var members strings.Builder
	for _, entry := range worldEngineSupport {
		standard := w.start.Add(days(entry.days)).Truncate(days(1))
		for _, part := range []string{
			"<DBMajorEngineVersion>", xmlText("Engine", entry.engine), xmlText("MajorEngineVersion", entry.version),
			"<SupportedEngineLifecycles><SupportedEngineLifecycle>", xmlText("LifecycleSupportName", "open-source-rds-standard-support"),
			xmlText("LifecycleSupportStartDate", iso(standard.Add(-days(1500)))), xmlText("LifecycleSupportEndDate", iso(standard)),
			"</SupportedEngineLifecycle><SupportedEngineLifecycle>", xmlText("LifecycleSupportName", "open-source-rds-extended-support"),
			xmlText("LifecycleSupportStartDate", iso(standard)), xmlText("LifecycleSupportEndDate", iso(standard.Add(days(3*365)))),
			"</SupportedEngineLifecycle></SupportedEngineLifecycles></DBMajorEngineVersion>",
		} {
			members.WriteString(part)
		}
	}
	writeQuery(writer, "DescribeDBMajorEngineVersions", "<DBMajorEngineVersions>"+members.String()+"</DBMajorEngineVersions>")
}
