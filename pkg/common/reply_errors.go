package common

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/utils"
	"github.com/aws/smithy-go"
	"github.com/slack-go/slack"
)

// These turn the answer of a service into an error. One that asks for a pause
// becomes a core.RateLimitError, and so the alert is sent again after it.

// telegramReply is what every answer of Telegram has.
type telegramReply struct {
	OK         *bool `json:"ok"`
	Code       int   `json:"error_code"`
	Parameters struct {
		RetryAfter float64 `json:"retry_after"`
	} `json:"parameters"`
}

// telegramError also reads the body of a success. The address of Telegram is
// fixed, so only an answer that says so has the message. Telegram names the pause
// in the body.
func telegramError(resp *http.Response, what string) error {
	if err := redirected(resp, "Telegram", false); err != nil {
		return err
	}
	got := readAnswer(resp)
	text, status := shownReply(got.text), resp.StatusCode
	var reply telegramReply
	if json.Unmarshal([]byte(got.text), &reply) != nil && got.long {
		reply.OK = okOf(got.text)
	}
	err := fmt.Errorf("%s returned non-200 status code: %d, body: %s", what, status, text)
	if status == http.StatusOK {
		if err := got.accepted("Telegram"); err != nil {
			return err
		}
		if reply.OK == nil {
			return &core.UnclearError{Err: errors.New("Something else came back in place of an answer of Telegram, so this alert may or may not have arrived. Check the channel, and whether a proxy answers in its place")}
		}
		if *reply.OK {
			return nil
		}
		// It is the answer that else comes with the status it names.
		status = cmp.Or(reply.Code, http.StatusBadRequest)
		err = fmt.Errorf("%s refused the message with code %d, body: %s", what, status, text)
	}
	if status == http.StatusTooManyRequests && reply.Parameters.RetryAfter > 0 {
		return core.RateLimitedFor(reply.Parameters.RetryAfter, "%w", err)
	}
	if status == http.StatusBadRequest && containsAny(strings.ToLower(text), "can't parse", "message is too long", "message text is empty", "must be encoded in utf-8",
		"text must be non-empty", "message_empty", "message_too_long", "entities_too_long") {
		return &formatRefusal{"status 400", err}
	}
	return core.RateLimited(&http.Response{StatusCode: status, Header: resp.Header}, err)
}

// okOf reads the ok of an answer of which the end is missing.
func okOf(text string) *bool {
	fields := json.NewDecoder(strings.NewReader(text))
	if start, err := fields.Token(); err != nil || start != json.Delim('{') {
		return nil
	}
	for {
		name, err := fields.Token()
		if err != nil {
			return nil
		}
		var value json.RawMessage
		if fields.Decode(&value) != nil {
			return nil
		}
		var ok bool
		if name == "ok" && json.Unmarshal(value, &ok) == nil {
			return &ok
		}
	}
}

// redirected returns an error for a redirect that was not followed, because the
// alert would be lost on the way or there were too many. Some services send a
// redirect after they took the alert. The error does not
// name the page, because an address can hold a token. canSet is set for a channel
// whose address is in its settings.
func redirected(resp *http.Response, channel string, canSet bool) error {
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
	default:
		return nil
	}
	if canSet {
		return &core.UnclearError{Err: fmt.Errorf("The address of %s sends Versus on to another address, so this alert may not have arrived. Set the new address in the settings of the channel", channel)}
	}
	return &core.UnclearError{Err: fmt.Errorf("Versus was sent on to another address in place of an answer of %s, so this alert may not have arrived. Check whether a proxy or a login page answers in its place", channel)}
}

// serviceAnswer is what a channel sent back.
type serviceAnswer struct {
	text string // the whole of it, up to maxAnswerBytes
	long bool   // it is longer than that
	err  error  // why it could not be read to its end
}

func readAnswer(resp *http.Response) serviceAnswer {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes+1))
	if err != nil && resp.Request != nil {
		err = core.SendError(resp.Request.Context(), err)
	}
	return serviceAnswer{utils.ValidText(utils.FirstBytes(string(body), maxAnswerBytes)), len(body) > maxAnswerBytes, err}
}

// webPage matches the start of a whole page. A receiver that answers with a few
// words of HTML has taken the message.
var webPage = regexp.MustCompile(`(?is)^(?:[\s\x{FEFF}]|<\?xml.*?\?>|<!--.*?-->)*<(?:!doctype\s+html|html|head|body)\b`)

// accepted is for an answer with the status of a success that names no error. It
// returns an error when the answer does not show that the channel has the alert.
// Text that is neither JSON nor a page is fine, because receivers that people
// write themselves answer with anything.
func (a serviceAnswer) accepted(channel string) error {
	var timeout *core.SendTimeoutError
	switch {
	case errors.As(a.err, &timeout):
		return &core.UnclearError{Err: a.err}
	case a.err != nil, !a.long && isCutJSON(a.text):
		return &core.UnclearError{Err: fmt.Errorf("The answer of %s ended too early, so this alert may or may not have arrived. Check the channel, and the proxy if you use one", channel)}
	case webPage.MatchString(a.text):
		return &core.UnclearError{Err: fmt.Errorf("A web page came back in place of an answer of %s, so this alert may or may not have arrived. Check the channel, its address if you set one, and whether a proxy or a login page answers there", channel)}
	}
	return nil
}

// isCutJSON reports whether text is the start of a JSON object or list.
func isCutJSON(text string) bool {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
		return false
	}
	var value json.RawMessage
	return errors.Is(json.NewDecoder(strings.NewReader(text)).Decode(&value), io.ErrUnexpectedEOF)
}

func containsAny(text string, parts ...string) bool {
	return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(text, part) })
}

// refusesRequest reports a status that says the message itself is wrong or too
// large. A 400 alone does not say so: a wrong address can give it too.
func refusesRequest(status int) bool {
	return status == http.StatusRequestEntityTooLarge || status == http.StatusUnprocessableEntity
}

// larkContentCodes are the answers of Lark to a message or card it cannot read
// or finds too large.
var larkContentCodes = []int{11246, 19002, 200621, 230025, 230099}

const (
	// larkBadRequest is a message that is malformed or too large. Lark has also
	// answered with it when it got too many requests, and then says so.
	larkBadRequest = 9499
	// larkBusy asks for a pause.
	larkBusy = 11232
)

// larkError also reads the body of a success: Lark refuses a message with
// status 200 and a code that is not zero.
func larkError(resp *http.Response) error {
	if err := redirected(resp, "Lark", true); err != nil {
		return err
	}
	got := readAnswer(resp)
	text := shownReply(got.text)
	var reply struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal([]byte(got.text), &reply) // an answer without a code is judged by its status
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && reply.Code == 0 {
		return got.accepted("Lark")
	}
	err := fmt.Errorf("lark API returned status code %d, body: %s", resp.StatusCode, text)
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return core.RateLimited(resp, err)
	case reply.Code == larkBusy, reply.Code == larkBadRequest && containsAny(strings.ToLower(reply.Msg), "too many", "frequen", "rate limit"):
		return core.RateLimitedFor(0, "%w", err)
	case reply.Code == larkBadRequest && resp.StatusCode < 500:
		// Nothing was taken. When the text does not say why, the message may
		// be fine and Lark busy: if the plain one is refused too, the alert is
		// sent again later.
		if !containsAny(strings.ToLower(reply.Msg), "bad request", "param") {
			err = core.RateLimitedFor(0, "%w", err)
		}
		return &formatRefusal{fmt.Sprintf("code %d", reply.Code), err}
	}
	if resp.StatusCode < 500 && slices.Contains(larkContentCodes, reply.Code) {
		return &formatRefusal{fmt.Sprintf("code %d", reply.Code), err}
	}
	if reply.Code == 0 && refusesRequest(resp.StatusCode) {
		return &formatRefusal{fmt.Sprintf("status %d", resp.StatusCode), err}
	}
	return core.RateLimited(resp, err)
}

// viberError also reads the body of a success, as larkError does.
func viberError(resp *http.Response) error {
	if err := redirected(resp, "Viber", false); err != nil {
		return err
	}
	got := readAnswer(resp)
	text := shownReply(got.text)
	var reply struct {
		Status int `json:"status"`
	}
	_ = json.Unmarshal([]byte(got.text), &reply)
	if resp.StatusCode == http.StatusOK && reply.Status == 0 {
		return got.accepted("Viber")
	}
	err := fmt.Errorf("viber API returned status code %d, body: %s", resp.StatusCode, text)
	if resp.StatusCode == http.StatusTooManyRequests {
		return core.RateLimited(resp, err)
	}
	switch reply.Status {
	case 12: // too many requests
		return core.RateLimitedFor(0, "%w", err)
	case 3, 4: // bad data, missing data
		if resp.StatusCode < 500 {
			return &formatRefusal{fmt.Sprintf("status %d", reply.Status), err}
		}
	}
	if reply.Status == 0 && refusesRequest(resp.StatusCode) {
		return &formatRefusal{fmt.Sprintf("status %d", resp.StatusCode), err}
	}
	return core.RateLimited(resp, err)
}

// teamsUndelivered is how an incoming webhook reports, with status 200, that
// Teams did not take the message, and teamsInnerStatus the status Teams gave.
var teamsUndelivered = regexp.MustCompile(`(?i)message delivery failed|HTTP error [0-9]{3}`)
var teamsInnerStatus = regexp.MustCompile(`HTTP error ([0-9]{3})`)

// teamsContentErrors are in the answers of a workflow and of an incoming webhook
// to a message they cannot read.
var teamsContentErrors = []string{"triggerinputschemamismatch", "invalidrequestcontent", "bad payload", "adaptive card", "adaptivecard", "text is required"}

// msteamsError also finds the failure an incoming webhook, a connector, reports
// with status 200. The answer of a workflow is free text and can repeat the
// alert, so its status alone says whether it took the message.
func msteamsError(resp *http.Response, connector bool) error {
	if err := redirected(resp, "Microsoft Teams", true); err != nil {
		return err
	}
	got := readAnswer(resp)
	text := shownReply(got.text)
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		if !connector || !teamsUndelivered.MatchString(got.text) {
			return got.accepted("Microsoft Teams")
		}
		if inner := teamsInnerStatus.FindStringSubmatch(got.text); inner != nil {
			status, _ = strconv.Atoi(inner[1])
		}
	}
	err := fmt.Errorf("MS Teams API returned %d status code: %s", status, text)
	switch {
	case status == http.StatusTooManyRequests && resp.StatusCode < 300:
		return core.RateLimitedFor(0, "%w", err)
	case refusesRequest(status), status == http.StatusBadRequest && (resp.StatusCode < 300 || containsAny(strings.ToLower(text), teamsContentErrors...)):
		return &formatRefusal{fmt.Sprintf("status %d", status), err}
	case status >= http.StatusInternalServerError, status < 300:
		return &core.UnclearError{Err: err} // without a status of Teams nobody knows
	}
	return core.RateLimited(resp, err)
}

// slackUnclearErrors are the answers of Slack when it stopped in the middle, and
// may have posted the message.
var slackUnclearErrors = []string{"internal_error", "fatal_error", "request_timeout", "service_unavailable"}

// slackContentErrors are the answers of Slack to a message it cannot read or
// finds too long.
var slackContentErrors = []string{"invalid_blocks", "invalid_blocks_format", "invalid_attachments", "too_many_attachments", "attachment_payload_limit_exceeded", "msg_too_long", "msg_blocks_too_long", "no_text", "invalid_arguments"}

func slackError(err error) error {
	var limited *slack.RateLimitedError
	if errors.As(err, &limited) {
		return &core.RateLimitError{After: limited.RetryAfter, Err: err}
	}
	var refused slack.SlackErrorResponse
	if errors.As(err, &refused) && slices.Contains(slackContentErrors, refused.Err) {
		return &formatRefusal{refused.Err, err}
	}
	var status slack.StatusCodeError
	var unreadable *json.SyntaxError
	if slices.Contains(slackUnclearErrors, refused.Err) || errors.As(err, &status) && status.Code >= http.StatusInternalServerError || errors.As(err, &unreadable) {
		return &core.UnclearError{Err: err}
	}
	return err
}

func awsError(err error) error {
	var refused smithy.APIError
	if errors.As(err, &refused) && strings.Contains(refused.ErrorCode(), "Throttling") {
		return &core.RateLimitError{Err: err}
	}
	return err
}
