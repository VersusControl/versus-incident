package common

import (
	"bytes"
	"encoding/base64"
	"io"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/config"
	"github.com/VersusControl/versus-incident/pkg/logging"
)

const fakeSecret = "Zx9fakeSecretValue77"

// A mail server can repeat the login it was given. The log shows its answer
// without it.
func TestMailServerAnswerIsLoggedWithoutTheLogin(t *testing.T) {
	login := base64.StdEncoding.EncodeToString([]byte("\x00versus\x00" + fakeSecret))
	provider := &EmailProvider{smtpHost: "127.0.0.1", username: "versus@example.invalid", password: "p"}
	for _, step := range []string{"MAIL", "RCPT"} {
		for kind, secret := range map[string]string{
			"login":    "AUTH PLAIN " + login,
			"password": "password=" + fakeSecret,
			"token":    "Bearer " + fakeSecret,
			"address":  "smtp://versus:" + fakeSecret + "@mail.example",
		} {
			mailWarnings = logging.Throttle{} // else a repeated line waits for its time
			var out bytes.Buffer
			log.SetOutput(&out)
			err := provider.mail(smtpTo(t, func(command string) string {
				if strings.HasPrefix(command, step) {
					return "550 policy refused " + secret
				}
				return ""
			}), []byte("Subject: x\r\n\r\nhello\r\n"), []string{"first@example.invalid"})
			log.SetOutput(os.Stderr)
			if err == nil {
				t.Errorf("%s %s: no error", step, kind)
			}
			if text := out.String(); strings.Contains(text, fakeSecret) || strings.Contains(text, login) || !strings.Contains(text, "policy refused") {
				t.Errorf("%s %s: log = %s", step, kind, text)
			}
		}
	}
}

// The address SNS sends to may hold a login.
func TestSNSEndpointIsPrintedWithoutItsLogin(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer read.Close()
	previous := os.Stdout
	os.Stdout = write
	cfg := &config.Config{}
	cfg.Queue.SNS = config.SNSConfig{Enable: true, TopicARN: "arn:aws:sns:us-east-1:123456789012:alerts", Endpoint: "https://versus:" + fakeSecret + "@versus.example", EndpointPath: "/sns?token=" + fakeSecret}
	_, err = NewListenerFactory(cfg).createSNSListener()
	os.Stdout = previous
	write.Close()
	if err != nil {
		t.Fatal(err)
	}
	printed, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(printed); strings.Contains(text, fakeSecret) || !strings.Contains(text, "https://versus.example/sns") {
		t.Errorf("printed %q", text)
	}
}
