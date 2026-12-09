package fakeaws

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The world's identity and leftover reads: a credential report holding the
// root user (MFA on, no key, password last used 518 days ago, as in every
// real account surveyed) and one user, versus-ci, with no credential, and no detached
// volume. Setters script the report's life cycle (not generated, being
// generated, recent, older than four hours), a reader policy that may not
// read or generate it, and a number of detached volumes.

// CredentialReportState is where the world's credential report is in its
// life cycle.
type CredentialReportState string

// Credential report states.
const (
	// CredentialReportPresent: a report generated an hour ago.
	CredentialReportPresent CredentialReportState = "present"
	// CredentialReportNotPresent: no report was ever generated.
	CredentialReportNotPresent CredentialReportState = "not_present"
	// CredentialReportGenerating: IAM is building one. Set directly, it
	// stays in progress; asked for by GenerateCredentialReport, it is ready
	// a minute later.
	CredentialReportGenerating CredentialReportState = "generating"
	// CredentialReportStale: the last report is six hours old.
	CredentialReportStale CredentialReportState = "stale"
)

// WorldVolumeCluster is the cluster the world's detached volumes name in
// their kubernetes.io/cluster tag.
const WorldVolumeCluster = "versus-eks"

func init() {
	for operation, handler := range map[string]worldHandler{
		"iam:GetCredentialReport":      (*Server).worldCredentialReport,
		"iam:GenerateCredentialReport": (*Server).worldGenerateCredentialReport,
		"ec2:DescribeVolumes":          (*Server).worldVolumes,
		"iam:GetRole":                  (*Server).worldGetRole,
		"iam:ListAttachedRolePolicies": (*Server).worldAttachedRolePolicies,
		"iam:ListRolePolicies":         (*Server).worldRolePolicies,
	} {
		worldHandlers[operation] = handler
	}
}

// identityState is the world's scripted credential report and volumes.
type identityState struct {
	report         CredentialReportState
	generatedAt    time.Time
	askedAt        time.Time
	reportDenied   bool
	generateDenied bool
	// generateSlow: IAM accepts a request to generate but the report is
	// not there for hours.
	generateSlow bool
	// buildTime is how long IAM takes to build a report it was asked for;
	// zero is a minute.
	buildTime time.Duration
	// malformed cuts the report's last row short.
	malformed bool
	// crossRoles is how many roles an outside account may assume.
	crossRoles int
	volumes    int
	volumesAge time.Duration
}

// SetCredentialReport sets the state of the world's credential report.
func (s *Server) SetCredentialReport(state CredentialReportState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.report, s.identity.generatedAt, s.identity.askedAt = state, time.Time{}, time.Time{}
	if state == CredentialReportGenerating {
		// Never done until the test moves it on.
		s.identity.askedAt = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
}

// SetCredentialReportDenied answers GetCredentialReport as AWS answers a
// reader policy that does not grant it.
func (s *Server) SetCredentialReportDenied(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.reportDenied = on
}

// SetGenerateCredentialReportDenied answers GenerateCredentialReport as AWS
// answers a reader policy that does not grant it.
func (s *Server) SetGenerateCredentialReportDenied(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.generateDenied = on
}

// SetCredentialReportSlow makes GenerateCredentialReport answer STARTED
// while the report stays as it is, as when IAM takes hours to build it.
func (s *Server) SetCredentialReportSlow(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.generateSlow = on
}

// SetCredentialReportBuildTime sets how long IAM takes to build a report
// after GenerateCredentialReport; until then it answers ReportInProgress.
func (s *Server) SetCredentialReportBuildTime(build time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.buildTime = build
}

// SetCredentialReportMalformed answers a report whose last row is cut
// short.
func (s *Server) SetCredentialReportMalformed(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.malformed = on
}

// SetCrossAccountRoles gives every account of the world count roles an
// outside account may assume, each used a week ago, with no policy
// attached.
func (s *Server) SetCrossAccountRoles(count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.crossRoles = count
}

func crossRoleName(index int) string { return fmt.Sprintf("partner-role-%03d", index) }

func (s *Server) worldGetRole(writer http.ResponseWriter, request awsRequest, w world) {
	name := request.params.Get("RoleName")
	writeQuery(writer, "GetRole", "<Role>"+xmlText("RoleName", name)+xmlText("Path", "/")+xmlText("RoleId", "AROAWORLD"+strings.ToUpper(name[len(name)-3:]))+
		xmlText("Arn", "arn:aws:iam::"+w.account+":role/"+name)+xmlText("CreateDate", iso(w.start.Add(-90*24*time.Hour)))+
		"<RoleLastUsed>"+xmlText("LastUsedDate", iso(w.start.Add(-7*24*time.Hour)))+xmlText("Region", w.region)+"</RoleLastUsed></Role>")
}

func (s *Server) worldAttachedRolePolicies(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeQuery(writer, "ListAttachedRolePolicies", "<AttachedPolicies/>"+xmlText("IsTruncated", "false"))
}

func (s *Server) worldRolePolicies(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeQuery(writer, "ListRolePolicies", "<PolicyNames/>"+xmlText("IsTruncated", "false"))
}

// SetDetachedVolumes gives every account and Region of the world count
// detached volumes created age ago, tagged by WorldVolumeCluster.
func (s *Server) SetDetachedVolumes(count int, age time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity.volumes, s.identity.volumesAge = count, age
}

// worldReport is the world's credential report CSV as of generated.
func worldReport(account string, generated time.Time) string {
	ts := func(ago time.Duration) string { return generated.Add(-ago).UTC().Format("2006-01-02T15:04:05Z") }
	noKey := "false,N/A,N/A,N/A,N/A"
	lines := []string{strings.Join(credentialReportColumns, ","),
		"<root_account>,arn:aws:iam::" + account + ":root," + ts(days(1500)) + ",true," + ts(days(518)) + "," + ts(days(1499)) +
			",not_supported,true," + noKey + "," + noKey + ",false,N/A,false,N/A",
		"versus-ci,arn:aws:iam::" + account + ":user/versus-ci," + ts(days(300)) + ",false,N/A,N/A,N/A,false," + noKey + "," + noKey +
			",false,N/A,false,N/A",
	}
	return strings.Join(lines, "\n")
}

func iamError(writer http.ResponseWriter, status int, code string) {
	writeBody(writer, "text/xml", status, `<ErrorResponse xmlns="https://iam.amazonaws.com/doc/2010-05-08/">`+
		`<Error><Type>Sender</Type>`+xmlText("Code", code)+`</Error>`+xmlText("RequestId", requestID)+`</ErrorResponse>`)
}

func (s *Server) worldCredentialReport(writer http.ResponseWriter, _ awsRequest, w world) {
	s.mu.Lock()
	state := s.identity
	build := state.buildTime
	if build <= 0 {
		build = time.Minute
	}
	if state.report == CredentialReportGenerating && !w.now.Before(state.askedAt.Add(build)) {
		s.identity.report, s.identity.generatedAt = CredentialReportPresent, state.askedAt.Add(build)
		state = s.identity
	}
	s.mu.Unlock()
	if state.reportDenied {
		iamError(writer, http.StatusForbidden, "AccessDenied")
		return
	}
	generated := w.now.Add(-time.Hour)
	switch state.report {
	case CredentialReportNotPresent:
		iamError(writer, http.StatusGone, "ReportNotPresent")
		return
	case CredentialReportGenerating:
		iamError(writer, http.StatusNotFound, "ReportInProgress")
		return
	case CredentialReportStale:
		generated = w.now.Add(-6 * time.Hour)
	}
	if !state.generatedAt.IsZero() {
		generated = state.generatedAt
	}
	csv := worldReport(w.account, generated)
	if state.malformed {
		csv = csv[:len(csv)-20]
	}
	content := base64.StdEncoding.EncodeToString([]byte(csv))
	writeQuery(writer, "GetCredentialReport", xmlText("Content", content)+xmlText("ReportFormat", "text/csv")+
		xmlText("GeneratedTime", iso(generated)))
}

func (s *Server) worldGenerateCredentialReport(writer http.ResponseWriter, _ awsRequest, w world) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity.generateDenied {
		iamError(writer, http.StatusForbidden, "AccessDenied")
		return
	}
	state := "COMPLETE"
	if s.identity.generateSlow {
		writeQuery(writer, "GenerateCredentialReport", xmlText("State", "STARTED")+xmlText("Description", "fixture"))
		return
	}
	switch s.identity.report {
	case CredentialReportNotPresent, CredentialReportStale:
		s.identity.report, s.identity.askedAt, s.identity.generatedAt = CredentialReportGenerating, w.now, time.Time{}
		state = "STARTED"
	case CredentialReportGenerating:
		state = "INPROGRESS"
	}
	writeQuery(writer, "GenerateCredentialReport", xmlText("State", state)+xmlText("Description", "fixture"))
}

// worldVolumes answers DescribeVolumes filtered to available volumes with
// the world's detached volumes, paged as EC2 pages them.
func (s *Server) worldVolumes(writer http.ResponseWriter, request awsRequest, w world) {
	s.mu.Lock()
	count, age := s.identity.volumes, s.identity.volumesAge
	s.mu.Unlock()
	ids := make([]string, 0, count+WorldAttachedVolumes)
	if !availableOnly(request) {
		// Without the status filter EC2 lists the attached volumes too,
		// first.
		for index := 0; index < WorldAttachedVolumes; index++ {
			ids = append(ids, fmt.Sprintf("vol-1%016d", index))
		}
	}
	for index := 0; index < count; index++ {
		ids = append(ids, fmt.Sprintf("vol-0%016d", index))
	}
	// EC2 pages volumes up to the MaxResults asked for, at most 500.
	size := min(max(queryInt(request, "MaxResults"), 5), 500)
	start, _ := strconv.Atoi(request.params.Get("NextToken"))
	start = min(max(start, 0), len(ids))
	end := min(start+size, len(ids))
	page, next := ids[start:end], ""
	if end < len(ids) {
		next = strconv.Itoa(end)
	}
	items := ""
	for _, id := range page {
		tags := [][2]string{{"kubernetes.io/cluster/" + WorldVolumeCluster, "owned"}, {"kubernetes.io/created-for/pvc/name", "data-" + id[len(id)-4:]}}
		if strings.HasPrefix(id, "vol-1") {
			items += attachedVolumeItem(id, w.region+"a", 100, w.start.Add(-age), tags)
			continue
		}
		items += volumeItem(id, w.region+"a", 100, false, w.start.Add(-age), tags)
	}
	writeEC2(writer, "DescribeVolumes", "<volumeSet>"+items+"</volumeSet>", next)
}

// WorldAttachedVolumes is how many attached volumes the world lists when
// DescribeVolumes is not filtered to available ones.
const WorldAttachedVolumes = 600

// availableOnly reports whether a DescribeVolumes request filters on
// status=available, as EC2's query protocol sends it.
func availableOnly(request awsRequest) bool {
	for index := 1; index <= 10; index++ {
		prefix := "Filter." + strconv.Itoa(index) + "."
		if request.params.Get(prefix+"Name") != "status" {
			continue
		}
		for value := 1; value <= 10; value++ {
			if request.params.Get(prefix+"Value."+strconv.Itoa(value)) == "available" {
				return true
			}
		}
	}
	return false
}

// attachedVolumeItem is one in-use volume in EC2's shape.
func attachedVolumeItem(id, zone string, size int, created time.Time, tags [][2]string) string {
	return "<item>" + xmlText("volumeId", id) + xmlText("size", strconv.Itoa(size)) + xmlText("availabilityZone", zone) +
		xmlText("status", "in-use") + xmlText("createTime", isoMillis(created)) + xmlText("volumeType", "gp3") +
		xmlText("encrypted", "false") + "<attachmentSet><item>" + xmlText("volumeId", id) + xmlText("instanceId", "i-0"+id[len(id)-8:]) +
		xmlText("device", "/dev/xvdf") + xmlText("status", "attached") + "</item></attachmentSet>" + ec2TagSet(tags) + "</item>"
}

// volumeItem is one available volume in EC2's shape.
func volumeItem(id, zone string, size int, encrypted bool, created time.Time, tags [][2]string) string {
	return "<item>" + xmlText("volumeId", id) + xmlText("size", strconv.Itoa(size)) + xmlText("availabilityZone", zone) +
		xmlText("status", "available") + xmlText("createTime", isoMillis(created)) + xmlText("volumeType", "gp3") +
		xmlText("encrypted", strconv.FormatBool(encrypted)) + "<attachmentSet/>" + ec2TagSet(tags) + "</item>"
}
