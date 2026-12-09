package awscapture

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Transport routes the collector's AWS calls: LookupEvents to the replay,
// EC2 to the captured inventory, and everything else to Next; with Next
// unset, every other call is answered empty (a JSON {} or an empty XML
// answer, as the call's protocol reads), so a unit the capture holds nothing
// for reads nothing.
type Transport struct {
	Replay Replay
	Next   http.RoundTripper
}

func (transport Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		read, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		body = read
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	host := request.URL.Host
	parts := strings.Split(host, ".")
	region := ""
	if len(parts) > 2 {
		region = parts[1]
	}
	capture := transport.Replay.Capture
	switch {
	case strings.HasPrefix(host, "cloudtrail.") && strings.Contains(request.Header.Get("X-Amz-Target"), "LookupEvents"):
		return transport.Replay.LookupEvents(request, body, region), nil
	case strings.HasPrefix(host, "sts."):
		if values, err := url.ParseQuery(string(body)); err == nil && values.Get("Action") == "GetCallerIdentity" {
			capture.count("sts/GetCallerIdentity")
			return answerXML(request, "GetCallerIdentity", "https://sts.amazonaws.com/doc/2011-06-15/",
				`<GetCallerIdentityResult><Arn>arn:aws:sts::`+capture.Account+`:assumed-role/versus-reader/capture</Arn>`+
					`<UserId>AROACAPTURE:capture</UserId><Account>`+capture.Account+`</Account></GetCallerIdentityResult>`), nil
		}
	case strings.HasPrefix(host, "eks."):
		return capture.EKS(request, region), nil
	case strings.HasPrefix(host, "ec2."):
		if values, err := url.ParseQuery(string(body)); err == nil && values.Get("Action") != "" {
			return capture.EC2(request, region, values), nil
		}
	}
	if transport.Next != nil {
		return transport.Next.RoundTrip(request)
	}
	capture.count(region + "/" + parts[0] + "/other")
	if values, err := url.ParseQuery(string(body)); err == nil && values.Get("Action") != "" {
		return ec2Answer(request, values.Get("Action"), ""), nil
	}
	answer := "{}"
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(answer)),
		ContentLength: int64(len(answer)), Request: request}, nil
}

func answerXML(request *http.Request, action, namespace, inner string) *http.Response {
	body := `<` + action + `Response xmlns="` + namespace + `">` + inner + `<ResponseMetadata><RequestId>capture</RequestId></ResponseMetadata></` + action + `Response>`
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: request}
}

// EKS answers the cluster list and each cluster's description from the
// captured inventory (the CLI's JSON is EKS's own); anything else about a
// cluster is answered empty.
func (capture *Capture) EKS(request *http.Request, region string) *http.Response {
	path := strings.Trim(request.URL.Path, "/")
	file := ""
	switch parts := strings.Split(path, "/"); {
	case path == "clusters":
		file = "eks-list-clusters.json"
	case len(parts) == 2 && parts[0] == "clusters":
		file = "eks/describe-" + parts[1] + ".json"
	}
	capture.count(region + "/eks/" + strings.SplitN(path+"/", "/", 2)[0])
	capture.mu.Lock()
	data := capture.inventory[region][file]
	capture.mu.Unlock()
	if file == "" || len(data) == 0 {
		data = []byte("{}")
	}
	data = epochTimes(data)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(data)),
		ContentLength: int64(len(data)), Request: request}
}

// epochTimes turns the CLI's ISO 8601 times in a REST JSON answer back into
// the epoch seconds the service sends on the wire.
func epochTimes(data []byte) []byte {
	var doc any
	if json.Unmarshal(data, &doc) != nil {
		return data
	}
	var walk func(value any) any
	walk = func(value any) any {
		switch typed := value.(type) {
		case map[string]any:
			for key, item := range typed {
				typed[key] = walk(item)
			}
		case []any:
			for index, item := range typed {
				typed[index] = walk(item)
			}
		case string:
			if len(typed) >= 20 && typed[4] == '-' && typed[10] == 'T' {
				if at, err := time.Parse(time.RFC3339Nano, typed); err == nil {
					return float64(at.UnixNano()) / 1e9
				}
			}
		}
		return value
	}
	encoded, err := json.Marshal(walk(doc))
	if err != nil {
		return data
	}
	return encoded
}
