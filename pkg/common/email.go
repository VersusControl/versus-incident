package common

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"html/template"
	"log/slog"
	"net"
	"net/smtp"
	"net/textproto"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/core"
	"github.com/VersusControl/versus-incident/pkg/logging"
	m "github.com/VersusControl/versus-incident/pkg/models"
	"github.com/VersusControl/versus-incident/pkg/utils"
)

type EmailProvider struct {
	sendScope
	kubernetesIssueTemplatePath string
	smtpHost                    string
	smtpPort                    string
	username                    string
	password                    string
	to                          string
	subject                     string
	templatePath                string
	// handOver replaces the connection to the mail server in tests.
	handOver func(ctx context.Context, message []byte, recipients []string) error
}

// loginAuth implements smtp.Auth for Office365's LOGIN authentication
type loginAuth struct {
	username, password string
}

func LoginAuth(username, password string) smtp.Auth {
	return &loginAuth{username, password}
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		switch string(fromServer) {
		case "Username:":
			return []byte(a.username), nil
		case "Password:":
			return []byte(a.password), nil
		default:
			return nil, fmt.Errorf("unexpected server challenge: %s", fromServer)
		}
	}
	return nil, nil
}

func NewEmailProvider(cfg config.EmailConfig) *EmailProvider {
	return &EmailProvider{
		kubernetesIssueTemplatePath: cfg.KubernetesIssueTemplatePath,
		smtpHost:                    cfg.SMTPHost,
		smtpPort:                    cfg.SMTPPort,
		username:                    cfg.Username,
		password:                    cfg.Password,
		to:                          cfg.To,
		subject:                     cfg.Subject,
		templatePath:                cfg.TemplatePath,
	}
}

func (e *EmailProvider) getAuth() smtp.Auth {
	// Use LOGIN auth for Office365/Outlook
	if strings.Contains(e.smtpHost, "office365.com") ||
		strings.Contains(e.smtpHost, "outlook.com") ||
		strings.Contains(e.smtpHost, "microsoft.com") {
		return LoginAuth(e.username, e.password)
	}
	// Use PLAIN auth for Gmail and others
	return smtp.PlainAuth("", e.username, e.password, e.smtpHost)
}

// Name implements core.AlertProvider.
func (e *EmailProvider) Name() string { return "email" }

// renderAlertTemplate renders the page of a mail until end. One over maxMailBytes ends
// with errRenderedFull, one that does too much with
// ErrTemplateTooLarge, and one that takes too long with ErrTemplateTooSlow.
func (e *EmailProvider) renderAlertTemplate(i *m.Incident, end time.Time) (string, error) {
	path := e.templateFor(i)
	tmpl, err := template.New(filepath.Base(path)).Funcs(utils.TemplateFuncsUntil(maxMailFieldText, end)).ParseFiles(path)
	if err != nil {
		return "", &templateParseError{err}
	}
	for _, t := range tmpl.Templates() {
		utils.BoundLoops(t.Tree)
	}
	render := func(content map[string]interface{}) (string, error) {
		body := boundedBuffer{limit: maxMailBytes}
		if err := withoutPanic(func() error { return tmpl.Execute(&body, content) }); err != nil {
			return "", err
		}
		return body.String(), nil
	}
	content := contentOf(i)
	if utils.IsAWSIssueIncident(content) {
		// An AWS issue alert leaves out its lower-priority lines first.
		return utils.FitAWSIssueAlert(content, utils.EmailAlertBudget, func(body string) int { return len(body) }, render)
	}
	return render(content)
}

func (e *EmailProvider) templateFor(i *m.Incident) string {
	return utils.AlertTemplatePath(contentOf(i), utils.ChannelEmail, e.templatePath, e.kubernetesIssueTemplatePath)
}

// alertBody is the page of an alert's mail, from an incident shortened until
// the page is one that servers take. It is rendered three times at most, in the
// time of one render. A page
// that took too long is not tried again, since the next one can take as long.
func (e *EmailProvider) alertBody(i *m.Incident) (body string, err error) {
	err = e.inTurn(contentOf(i), func() (err error) {
		body, err = e.fittingPage(i)
		return err
	})
	return body, err
}

func (e *EmailProvider) fittingPage(i *m.Incident) (string, error) {
	end := time.Now().Add(utils.MaxRenderTime)
	body, err := e.renderAlertTemplate(i, end)
	if err == nil && strings.TrimSpace(body) == "" {
		return "<p>" + utils.EmptyIncident + "</p>", nil
	}
	if i.Content == nil || !errors.Is(err, errRenderedFull) && !errors.Is(err, utils.ErrTemplateTooLarge) {
		return body, err
	}
	render := func(limit int) (string, error) {
		short, err := shortMailIncident(i, limit)
		if err != nil {
			return "", err
		}
		return e.renderAlertTemplate(short, end)
	}
	// A page of short fields shows how much longer they may be. If there is
	// none, no other can be made: the short version says more.
	small, err := render(minMailFieldBytes)
	if err != nil {
		return "", err
	}
	limit := min(minMailFieldBytes*int(maxMailBytes*9/10/int64(len(small)+1)), maxMailFieldBytes)
	if limit > 2*minMailFieldBytes {
		if body, err := render(limit); err == nil {
			small = body
		}
	}
	return noteShortened(small), nil
}

// SendAlert implements core.AlertProvider.
func (e *EmailProvider) SendAlert(i *m.Incident) error {
	_, err := e.SendAlertWithNote(i)
	return err
}

// SendAlertWithNote sends an alert. The note is what the incident says of an
// alert that arrived in another form than its template makes, or "".
func (e *EmailProvider) SendAlertWithNote(i *m.Incident) (note string, err error) {
	// Parse recipients (support multiple comma-separated email addresses)
	recipients := parseRecipients(e.to)
	if len(recipients) == 0 {
		return "", fmt.Errorf("no valid email recipients found")
	}
	last, path := e.lastMoment(), e.templateFor(i)
	body, err := e.alertBody(i)
	if err != nil {
		templateFailed(e.Name(), path, err)
		var why string
		why, note = shortReason(err)
		body = shortPage(e.shortVersion(e.Name(), utils.HTMLStyle, i, why, ackAddress(i), false))
	} else {
		templateWorked(e.Name(), path)
	}
	return e.sendOnceMore(last, e.Name(), path, note, func(ctx context.Context) error {
		return e.sendMessage(ctx, e.alertMessage(body), recipients)
	}, func(ctx context.Context) error {
		text := e.shortVersion(e.Name(), utils.PlainStyle, i, plainVersionText, ackAddress(i), true)
		return e.sendMessage(ctx, e.message("text/plain", text), recipients)
	})
}

// SendShortVersion implements ShortSender.
func (e *EmailProvider) SendShortVersion(i *m.Incident) (note string, err error) {
	recipients := parseRecipients(e.to)
	if len(recipients) == 0 {
		return "", fmt.Errorf("no valid email recipients found")
	}
	return e.sendOnceMore(e.lastMoment(), e.Name(), "", NoteStopped, func(ctx context.Context) error {
		return e.sendMessage(ctx, e.alertMessage(shortPage(e.stoppedVersion(e.Name(), utils.HTMLStyle, i, false))), recipients)
	}, func(ctx context.Context) error {
		return e.sendMessage(ctx, e.message("text/plain", e.stoppedVersion(e.Name(), utils.PlainStyle, i, true)), recipients)
	})
}

// shortPage is the page of a mail with a short version.
func shortPage(text string) string {
	return "<html><body><p>" + strings.ReplaceAll(text, "\n", "<br>\n") + "</p></body></html>"
}

// alertMessage builds the headers and the HTML body of an alert mail.
func (e *EmailProvider) alertMessage(body string) []byte { return e.message("text/html", body) }

func (e *EmailProvider) message(contentType, body string) []byte {
	// Set email headers
	headers := make(map[string]string)
	headers["From"] = e.username
	headers["To"] = e.to
	headers["Subject"] = e.subject
	headers["MIME-Version"] = "1.0"
	headers["Content-Type"] = contentType + "; charset=UTF-8"
	if hasLongLine(body) {
		headers["Content-Transfer-Encoding"] = "base64"
	}

	// Construct message
	var message bytes.Buffer
	for key, value := range headers {
		message.WriteString(fmt.Sprintf("%s: %s\r\n", key, config.OneLine(value)))
	}
	message.WriteString("\r\n")
	if headers["Content-Transfer-Encoding"] == "" {
		message.WriteString(body)
		return message.Bytes()
	}
	// Each line holds 57 bytes as 76 characters, written straight into the
	// message, so that a large mail is held once.
	const lineBytes = 57
	message.Grow((len(body)/lineBytes + 1) * (base64.StdEncoding.EncodedLen(lineBytes) + len("\r\n")))
	for len(body) > 0 {
		n := min(len(body), lineBytes)
		message.Write(base64.StdEncoding.AppendEncode(message.AvailableBuffer(), []byte(body[:n])))
		message.WriteString("\r\n")
		body = body[n:]
	}
	return message.Bytes()
}

// sendMessage opens an authenticated SMTP connection and writes the raw
// message to the recipients. Shared by SendAlert (template body) and
// SendAttachment (MIME report).
func (e *EmailProvider) sendMessage(ctx context.Context, message []byte, recipients []string) error {
	handOver := e.deliver
	if e.handOver != nil {
		handOver = e.handOver
	}
	return core.SendError(ctx, handOver(ctx, message, recipients))
}

// deliver talks SMTP. The end of ctx closes the connection, which ends the
// dial, the TLS handshake and any read or write of a server that went silent.
func (e *EmailProvider) deliver(ctx context.Context, message []byte, recipients []string) error {
	// Create a custom SMTP client with TLS
	addr := fmt.Sprintf("%s:%s", e.smtpHost, e.smtpPort)
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to dial SMTP server: %w", err)
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer stop()
	conn, err := smtp.NewClient(&limitedConn{Conn: raw, remaining: maxSMTPReplyBytes}, e.smtpHost)
	if err != nil {
		return fmt.Errorf("failed to dial SMTP server: %w", err)
	}
	defer conn.Close()

	// Only use STARTTLS if not using port 465 (SSL)
	if e.smtpPort != "465" {
		tlsConfig := &tls.Config{
			ServerName: e.smtpHost,
		}
		if err := conn.StartTLS(tlsConfig); err != nil {
			return fmt.Errorf("failed to start TLS: %w", err)
		}
	}

	return e.mail(conn, message, recipients)
}

// mail signs in and hands the message over.
func (e *EmailProvider) mail(conn *smtp.Client, message []byte, recipients []string) error {
	if err := conn.Auth(e.getAuth()); err != nil {
		return smtpError("failed to authenticate", err)
	}

	// Send the email
	if err := conn.Mail(e.username); err != nil {
		return smtpError("failed to set sender", err)
	}

	// Add all recipients to the email
	refused, err := addRecipients(conn, recipients)
	if err != nil {
		return smtpError("failed to set the recipients", err)
	}

	w, err := conn.Data()
	if err != nil {
		return smtpError("failed to open data connection", err)
	}

	if _, err = w.Write(message); err != nil {
		return fmt.Errorf("failed to write message: %w", err)
	}

	if err = w.Close(); err != nil {
		failed := smtpError("failed to close data connection", err)
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 500 {
			// The server read the whole mail and took it for no recipient.
			return &formatRefusal{fmt.Sprintf("code %d", reply.Code), failed}
		}
		if reply == nil {
			return &core.UnclearError{Err: failed} // no answer to the whole mail
		}
		return failed
	}

	// The server has taken the mail. How the connection ends changes nothing.
	if err := conn.Quit(); err != nil {
		logging.Debugf("email: the server took the mail and then did not end the connection properly: %v", utils.SafeErrorText(err))
	}
	if refused > 0 {
		return &core.UnclearError{Err: fmt.Errorf("The mail server refused %d of %d recipients; the others got the mail. The log of Versus names them", refused, len(recipients))}
	}
	return nil
}

var mailWarnings logging.Throttle

// maxMailWarnings bounds how many refused addresses are remembered. A request can
// pick any address, so further ones share their warnings.
const maxMailWarnings = 1000

// addRecipients adds every recipient the server takes, and returns how many it
// refused. When it takes none, or the connection ends, that is an error. The
// error names no address, because it is shown to the sender of the alert.
func addRecipients(conn *smtp.Client, recipients []string) (refused int, err error) {
	code := 0
	for _, recipient := range recipients {
		err := conn.Rcpt(recipient)
		if err == nil {
			continue
		}
		var reply *textproto.Error
		if !errors.As(err, &reply) {
			return 0, err
		}
		refused++
		code = reply.Code
		key := recipient
		if mailWarnings.Len() >= maxMailWarnings {
			key = "other recipients"
		}
		mailWarnings.Fail(slog.LevelWarn, key, strconv.Itoa(reply.Code), "email: the mail server refused the recipient %s with %q; check the address in alert.email, or in email_to of the URL the alert is sent to", recipient, utils.SafeErrorText(reply))
	}
	if refused == len(recipients) {
		return 0, &textproto.Error{Code: code, Msg: "every recipient was refused"}
	}
	return refused, nil
}

// smtpError is an error of one SMTP step. A temporary refusal is a request to
// try again later. The answer of the server can hold an address, so it only
// goes to the log.
func smtpError(step string, err error) error {
	var reply *textproto.Error
	if !errors.As(err, &reply) {
		return fmt.Errorf("%s: %w", step, err)
	}
	mailWarnings.Fail(slog.LevelWarn, step, strconv.Itoa(reply.Code), "email: %s: the mail server answered %q; check the alert.email settings", step, utils.SafeErrorText(reply))
	refused := fmt.Errorf("%s: the mail server answered with code %d. The log of Versus has the whole answer", step, reply.Code)
	switch reply.Code {
	case 421, 450, 451, 452:
		return &core.RateLimitError{Err: refused}
	}
	return refused
}

// SendAttachment implements core.AttachmentSender: it emails the report as
// a multipart/related MIME message with the PNG inline (referenced by a
// Content-ID) and the redacted caption as the text body.
func (e *EmailProvider) SendAttachment(i *m.Incident, att core.Attachment) error {
	if len(att.Data) == 0 {
		return fmt.Errorf("email: empty attachment")
	}
	recipients := parseRecipients(e.to)
	if len(recipients) == 0 {
		return fmt.Errorf("no valid email recipients found")
	}
	subject := e.subject
	if subject == "" {
		subject = "Incident report"
	}
	msg := buildReportMIME(e.username, e.to, subject, att)
	ctx, cancel := e.beginUpload()
	defer cancel()
	return e.sendMessage(ctx, msg, recipients)
}

// buildReportMIME assembles a multipart/related message with the report
// image inline (cid:report) and the caption as the HTML body. Pure and
// side-effect free so it is unit-testable without an SMTP server.
func buildReportMIME(from, to, subject string, att core.Attachment) []byte {
	from, to, subject = config.OneLine(from), config.OneLine(to), config.OneLine(subject)
	const boundary = "versus-report-boundary-8f2a1c"
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", from)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", subject)
	b.WriteString("MIME-Version: 1.0\r\n")
	fmt.Fprintf(&b, "Content-Type: multipart/related; boundary=%q\r\n\r\n", boundary)

	// HTML body part (caption).
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	b.WriteString("Content-Type: text/html; charset=UTF-8\r\n\r\n")
	caption := strings.ReplaceAll(html.EscapeString(att.Caption), "\n", "<br/>")
	fmt.Fprintf(&b, "<p>%s</p>\r\n<img src=\"cid:report\" alt=\"incident report\"/>\r\n\r\n", caption)

	// Image part (base64, inline via Content-ID).
	fmt.Fprintf(&b, "--%s\r\n", boundary)
	fmt.Fprintf(&b, "Content-Type: %s\r\n", config.OneLine(att.MIME))
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("Content-ID: <report>\r\n")
	fmt.Fprintf(&b, "Content-Disposition: inline; filename=%q\r\n\r\n", att.Filename)
	enc := base64.StdEncoding.EncodeToString(att.Data)
	for i := 0; i < len(enc); i += 76 {
		end := i + 76
		if end > len(enc) {
			end = len(enc)
		}
		b.WriteString(enc[i:end])
		b.WriteString("\r\n")
	}
	fmt.Fprintf(&b, "\r\n--%s--\r\n", boundary)
	return b.Bytes()
}

// parseRecipients splits a comma-separated list of email addresses
// and returns a slice of trimmed email addresses
func parseRecipients(to string) []string {
	if to == "" {
		return nil
	}

	// Split the string by commas
	emails := strings.Split(to, ",")

	// Trim whitespace from each email address
	var validEmails []string
	for _, email := range emails {
		trimmedEmail := strings.TrimSpace(email)
		if trimmedEmail != "" {
			validEmails = append(validEmails, trimmedEmail)
		}
	}

	return validEmails
}
