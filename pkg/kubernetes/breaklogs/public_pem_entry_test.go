package breaklogs

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/redaction"
)

// certificateChain returns the lines of a two-certificate PEM chain, an RSA
// 2048 leaf and an EC P-256 issuer, as a program prints a chain it could not
// verify. Both certificates are public data.
func certificateChain(t *testing.T) []string {
	t.Helper()
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	issuer := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "example issuer"},
		NotBefore:             at,
		NotAfter:              at.AddDate(1, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	issuerDER, err := x509.CreateCertificate(rand.Reader, issuer, issuer, &ecKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "api.example.test"},
		DNSNames:     []string{"api.example.test"},
		NotBefore:    at,
		NotAfter:     at.AddDate(1, 0, 0),
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, issuer, &rsaKey.PublicKey, ecKey)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, der := range [][]byte{leafDER, issuerDER} {
		block := strings.TrimSuffix(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), "\n")
		lines = append(lines, strings.Split(block, "\n")...)
	}
	return lines
}

// TestCertificateChainUnderAnErrorStaysReadable prints a public certificate
// chain under an error line, indented or not, scrubs each line as the log
// reads do and the whole text as a Pod log read does, joins the lines and
// scrubs each joined entry again, as the learning worker does before a
// sample leaves it. A certificate is not a private key: no line of it
// becomes the private key marker, the entry keeps the chain as printed, and
// the info line after the chain is an entry of its own.
func TestCertificateChainUnderAnErrorStaysReadable(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	chain := certificateChain(t)
	for _, indent := range []string{"  ", "\t", ""} {
		lines := []string{"ERROR x509: certificate signed by unknown authority, chain:"}
		for _, line := range chain {
			scrubbed := redactor.Scrub(indent + line)
			if scrubbed != indent+line {
				t.Errorf("indent=%q: line %q scrubbed to %q, want it unchanged", indent, indent+line, scrubbed)
			}
			lines = append(lines, scrubbed)
		}
		next := "INFO retrying the upstream in 5s"
		lines = append(lines, next)
		// A Pod log read whole is scrubbed as one value.
		if payload := strings.Join(lines, "\n"); redactor.Scrub(payload) != payload {
			t.Errorf("indent=%q: a Pod log read whole scrubbed to %q, want it unchanged", indent, redactor.Scrub(payload))
		}
		entries := JoinLines(lines)
		last := entries[len(entries)-1]
		if last.Text != next {
			t.Errorf("indent=%q: last entry %q, want the info line %q on its own", indent, last.Text, next)
		}
		for _, entry := range entries {
			if strings.Contains(entry.Text, next) && entry.Text != next {
				t.Errorf("indent=%q: the info line was joined into %q", indent, entry.Text)
			}
			scrubbed := redactor.Scrub(entry.Text)
			if strings.Contains(scrubbed, redaction.PrivateKeyMarker) {
				t.Errorf("indent=%q: entry %q scrubbed to %q: a certificate read as a private key", indent, entry.Text, scrubbed)
			}
			if scrubbed != entry.Text {
				t.Errorf("indent=%q: entry %q scrubbed to %q, want it unchanged", indent, entry.Text, scrubbed)
			}
		}
		if indent != "" {
			if len(entries) != 2 {
				t.Fatalf("indent=%q: %d entries, want the error with its chain and the info line", indent, len(entries))
			}
			if want := strings.Join(lines[:len(lines)-1], "\n"); entries[0].Text != want {
				t.Errorf("indent=%q: error entry %q, want the chain kept as printed %q", indent, entries[0].Text, want)
			}
		}
	}
}

// TestJWTAndBase64PayloadKeepTheirRedaction checks that the private key rules
// leave alone what is not a key: a JWT gets the JWT marker and nothing else,
// in a line and inside a joined entry, and a base64 payload line, alone or
// under a log line, stays as written.
func TestJWTAndBase64PayloadKeepTheirRedaction(t *testing.T) {
	redactor, errs := redaction.NewRedactor(false, nil)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	enc := base64.RawURLEncoding
	jwt := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT","kid":"k1"}`)) + "." +
		enc.EncodeToString([]byte(`{"sub":"1234567890","name":"Ann","iat":1767225600,"exp":1767229200,"aud":"api"}`)) + "." +
		enc.EncodeToString(make([]byte, 256))
	for _, c := range []struct{ in, want string }{
		{"WARN rejected token " + jwt + " for /api", "WARN rejected token <REDACTED:jwt> for /api"},
		{"ERROR auth failed\n  presented " + jwt + "\n  reason: expired", "ERROR auth failed\n  presented <REDACTED:jwt>\n  reason: expired"},
	} {
		if got := redactor.Scrub(c.in); got != c.want {
			t.Errorf("Scrub(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	payload := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("order 42 shipped to warehouse 7; ", 8)))
	for _, value := range []string{
		payload,
		"INFO webhook body " + payload,
		"INFO webhook body\n  " + payload + "\nINFO done",
		"DEBUG chunk\n" + payload[:64] + "\nDEBUG next chunk",
	} {
		if got := redactor.Scrub(value); got != value {
			t.Errorf("Scrub(%q) = %q, want it unchanged", value, got)
		}
	}
}
