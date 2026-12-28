package redaction

import (
	"crypto/ed25519"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

// encodedPEM is a whole PEM block encoded once more in base64, as a
// Kubernetes Secret holds it.
type encodedPEM struct {
	name, text string
}

// encodedPrivateKeys builds base64 and base64url encodings of PEM private
// keys: EC P-256 PKCS#8 and SEC1, RSA 2048 PKCS#1, and blocks labelled as an
// OpenSSH key and a PGP private key block.
func encodedPrivateKeys(t *testing.T) []encodedPEM {
	t.Helper()
	ecKey, rsaKey := fixedECKey(t), fixedRSAKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	sec1, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	encode := func(kind string, der []byte, headers map[string]string) []byte {
		return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der, Headers: headers})
	}
	return []encodedPEM{
		{"EC PKCS#8", base64.StdEncoding.EncodeToString(encode("PRIVATE KEY", pkcs8, nil))},
		{"EC SEC1", base64.StdEncoding.EncodeToString(encode("EC PRIVATE KEY", sec1, nil))},
		{"RSA PKCS#1", base64.StdEncoding.EncodeToString(encode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey), nil))},
		{"OpenSSH", base64.StdEncoding.EncodeToString(encode("OPENSSH PRIVATE KEY", pkcs8, nil))},
		{"PGP", base64.StdEncoding.EncodeToString(encode("PGP PRIVATE KEY BLOCK", pkcs8, map[string]string{"Version": "BCPG v1.70"}))},
		// The comment's "???" encodes to "_" in base64url.
		{"PGP base64url unpadded", base64.RawURLEncoding.EncodeToString(encode("PGP PRIVATE KEY BLOCK", pkcs8, map[string]string{"Comment": "rotate??? yes"}))},
	}
}

// encodedPublicBlocks builds base64 encodings of a certificate and a public
// key: public data that must be kept.
func encodedPublicBlocks(t *testing.T) []encodedPEM {
	t.Helper()
	ecKey := fixedECKey(t)
	certificate := fixedCertificate(t, "api.example.test")
	public, err := x509.MarshalPKIXPublicKey(&ecKey.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return []encodedPEM{
		{"certificate", base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}))},
		{"public key", base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}))},
	}
}

// fixedCertificate returns the same certificate for name on every run: an
// EC P-256 public key signed with a fixed Ed25519 key, whose signatures do
// not depend on randomness.
func fixedCertificate(t testing.TB, name string) []byte {
	t.Helper()
	signer := ed25519.NewKeyFromSeed(fixedBytes("certificate signer", ed25519.SeedSize))
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	issuer := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Example Test CA"}, NotBefore: at, NotAfter: at.AddDate(5, 0, 0)}
	template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: name}, NotBefore: at, NotAfter: at.AddDate(1, 0, 0)}
	certificate, err := x509.CreateCertificate(nil, template, issuer, &fixedECKey(t).PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

// wrapLines cuts text into lines of width characters.
func wrapLines(text string, width int) []string {
	var lines []string
	for len(text) > width {
		lines, text = append(lines, text[:width]), text[width:]
	}
	return append(lines, text)
}

// encodedLeak returns the first 12 characters in a row of token found in
// text.
func encodedLeak(text, token string) string {
	for start := 0; start+12 <= len(token); start += 6 {
		if strings.Contains(text, token[start:start+12]) {
			return token[start : start+12]
		}
	}
	return ""
}

// TestScrubRemovesBase64EncodedPrivateKey covers a private key encoded
// whole in base64, as a Secret dumped in YAML or JSON or a key=value log
// line shows it, on one line or wrapped by a YAML block scalar or a base64
// tool: the whole token becomes the marker and the text around it is kept.
func TestScrubRemovesBase64EncodedPrivateKey(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	for _, key := range encodedPrivateKeys(t) {
		if !strings.HasPrefix(key.text, base64PEMBegin) {
			t.Fatalf("%s: encoding %.20q does not start with %q", key.name, key.text, base64PEMBegin)
		}
		if strings.HasSuffix(key.name, "base64url unpadded") && !strings.ContainsAny(key.text, "-_") {
			t.Fatalf("%s: encoding has no base64url character", key.name)
		}
		block := strings.Join(wrapLines(key.text, 76), "\n    ")
		cases := []struct{ in, want string }{
			{"  tls.key: " + key.text, "  tls.key: " + PrivateKeyMarker},
			{"  key.pem: " + key.text + "\n  ca.crt: none", "  key.pem: " + PrivateKeyMarker + "\n  ca.crt: none"},
			{`{"kind":"Secret","data":{"tls.key":"` + key.text + `"}}`, `{"kind":"Secret","data":{"tls.key":"` + PrivateKeyMarker + `"}}`},
			{"ERROR bad secret data=" + key.text + " in default/web", "ERROR bad secret data=" + PrivateKeyMarker + " in default/web"},
			{"data:\n  tls.key: |\n    " + block + "\n  tls.crt: none", "data:\n  tls.key: |\n    " + PrivateKeyMarker + "\n  tls.crt: none"},
			{strings.Join(wrapLines(key.text, 64), "\r\n") + "\r\nINFO done", PrivateKeyMarker + "\r\nINFO done"},
		}
		for _, c := range cases {
			got := redactor.Scrub(c.in)
			if leak := encodedLeak(got, key.text); leak != "" {
				t.Errorf("%s: %q of the encoded key is left in %q", key.name, leak, got)
			}
			if got != c.want {
				t.Errorf("%s: Scrub(%.60q…) = %q, want %q", key.name, c.in, got, c.want)
			}
		}
	}
}

// TestScrubKeepsBase64EncodedPublicBlocks: a certificate or a public key
// encoded in base64, a plain base64 payload and a JWT are kept, even next to
// an encoded private key, which alone becomes the marker.
func TestScrubKeepsBase64EncodedPublicBlocks(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	key := encodedPrivateKeys(t)[0]
	payload := base64.StdEncoding.EncodeToString([]byte("-----BEGIN of the batch, 42 orders shipped to warehouse 7"))
	for _, block := range append(encodedPublicBlocks(t), encodedPEM{"payload", payload}) {
		if !strings.HasPrefix(block.text, base64PEMBegin) {
			t.Fatalf("%s: encoding %.20q does not start with %q", block.name, block.text, base64PEMBegin)
		}
		for _, value := range []string{
			"  tls.crt: " + block.text,
			`{"data":{"ca.crt":"` + block.text + `"}}`,
			"data:\n  ca.crt: |\n    " + strings.Join(wrapLines(block.text, 76), "\n    "),
		} {
			if got := redactor.Scrub(value); got != value {
				t.Errorf("%s: Scrub(%.60q…) = %q, want it unchanged", block.name, value, got)
			}
		}
		both := "  tls.crt: " + block.text + "\n  tls.key: " + key.text
		if got, want := redactor.Scrub(both), "  tls.crt: "+block.text+"\n  tls.key: "+PrivateKeyMarker; got != want {
			t.Errorf("%s: Scrub = %q, want %q", block.name, got, want)
		}
	}
	jwt := "eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxMjMifQ.c2lnbmF0dXJl"
	if got := redactor.Scrub("token " + jwt); got != "token <REDACTED:jwt>" {
		t.Errorf("JWT: Scrub = %q", got)
	}
}

// privateKeyPEM returns the fixed EC P-256 key as PKCS#8 PEM text.
func privateKeyPEM(t testing.TB) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(fixedECKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

// TestScrubRemovesBase64KeyAfterTextOfAnyLength covers a key whose PEM
// text has 1 or 2 bytes (mod 3) of other text before its BEGIN line, as
// openssl pkcs12 prints Bag Attributes before the key, or a leading line
// break: its encoding does not start with the encoding of "-----BEGIN".
func TestScrubRemovesBase64KeyAfterTextOfAnyLength(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	key := privateKeyPEM(t)
	prefixes := []string{
		"\n", " ", "\r\n", "# k\n",
		"Bag Attributes\n    localKeyID: 01 00 00 00 \nKey Attributes: <No Attributes>\n",
	}
	alignments := map[int]bool{}
	for _, prefix := range prefixes {
		alignments[len(prefix)%3] = true
		token := base64.StdEncoding.EncodeToString(append([]byte(prefix), key...))
		for _, c := range []struct{ in, want string }{
			{"  tls.key: " + token, "  tls.key: " + PrivateKeyMarker},
			{`{"data":{"key.pem":"` + token + `"}}`, `{"data":{"key.pem":"` + PrivateKeyMarker + `"}}`},
			{"ERROR bad secret data=" + token + " in default/web", "ERROR bad secret data=" + PrivateKeyMarker + " in default/web"},
		} {
			got := redactor.Scrub(c.in)
			if leak := encodedLeak(got, token); leak != "" {
				t.Errorf("prefix %q: %q of the encoded key is left in %q", prefix, leak, got)
			}
			if got != c.want {
				t.Errorf("prefix %q: Scrub(%.60q…) = %q, want %q", prefix, c.in, got, c.want)
			}
		}
	}
	if !alignments[1] || !alignments[2] {
		t.Fatalf("prefix lengths cover alignments %v, want 1 and 2 mod 3", alignments)
	}
}

// TestScrubRemovesBase64KeyWrappedWithEscapedLineBreaks covers base64 wrapped
// at 76 with its line breaks written as escapes, as a JSON string or an env
// dump of `base64 key.pem` shows it: every piece goes, and with any amount
// of text before the key, the encoding of its BEGIN line may fall across a
// break.
func TestScrubRemovesBase64KeyWrappedWithEscapedLineBreaks(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	key := privateKeyPEM(t)
	for _, escape := range []string{`\n`, `\r\n`, `\\n`} {
		for comment := 0; comment <= 60; comment++ {
			text := append([]byte(strings.Repeat("#", comment)+"\n"), key...)
			if comment == 0 {
				text = key
			}
			token := base64.StdEncoding.EncodeToString(text)
			wrapped := strings.Join(wrapLines(token, 76), escape)
			for _, value := range []string{
				`{"level":"error","msg":"KEY_B64=` + wrapped + escape + `INFO done"}`,
				"KEY_B64=" + wrapped + escape,
			} {
				got := redactor.Scrub(value)
				if leak := encodedLeak(got, token); leak != "" {
					t.Fatalf("escape %s, %d bytes before the key: %q of the encoded key is left in %q", escape, comment, leak, got)
				}
				if !strings.Contains(got, "KEY_B64="+PrivateKeyMarker) {
					t.Errorf("escape %s, %d bytes before the key: Scrub = %q, want the marker after KEY_B64=", escape, comment, got)
				}
				if strings.HasPrefix(value, "{") && !strings.HasSuffix(got, ` done"}`) {
					t.Errorf("escape %s, %d bytes before the key: Scrub = %q lost the text after the key", escape, comment, got)
				}
			}
		}
	}
}

// TestScrubRemovesBase64KeyAfterALongCertificateChain covers a key encoded
// after a chain of certificates longer than 16 KiB of base64, on one line
// and wrapped, while the chain alone, on one line or wrapped at escaped
// line breaks, is kept.
func TestScrubRemovesBase64KeyAfterALongCertificateChain(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixedCertificate(t, "chain.example.test")})
	var chain []byte
	for len(chain) < 3<<13 {
		chain = append(chain, certificate...)
	}
	keyed := base64.StdEncoding.EncodeToString(append(append([]byte{}, chain...), privateKeyPEM(t)...))
	kept := base64.StdEncoding.EncodeToString(chain)
	if len(kept) <= 16<<10 {
		t.Fatalf("chain encodes to %d characters, want more than 16 KiB", len(kept))
	}
	for _, c := range []struct{ name, value, want string }{
		{"one line", "  tls.key: " + keyed, "  tls.key: " + PrivateKeyMarker},
		{"YAML block", "  tls.key: |\n    " + strings.Join(wrapLines(keyed, 76), "\n    ") + "\n  ca.crt: none", "  tls.key: |\n    " + PrivateKeyMarker + "\n  ca.crt: none"},
		{"escaped", `{"msg":"` + strings.Join(wrapLines(keyed, 76), `\n`) + `"}`, `{"msg":"` + PrivateKeyMarker + `"}`},
	} {
		got := redactor.Scrub(c.value)
		if leak := encodedLeak(got[max(0, len(got)-4096):], keyed[len(keyed)-400:]); leak != "" {
			t.Errorf("%s: %q of the encoded key is left", c.name, leak)
		}
		if got != c.want {
			t.Errorf("%s: Scrub = %.120q…, want %q", c.name, got, c.want)
		}
	}
	for _, value := range []string{"  ca.crt: " + kept, `{"msg":"` + strings.Join(wrapLines(kept, 76), `\n`) + `"}`} {
		if got := redactor.Scrub(value); got != value {
			t.Errorf("a long certificate chain was changed: %.120q…", got)
		}
	}
}

// TestBase64PrivateKeyWorkIsBoundedPerHit: each place that encodes the start
// of a PEM BEGIN line is decoded over a fixed window, so many such places,
// in short tokens or in one long one, are each looked at once and kept when
// none is a private key.
func TestBase64PrivateKeyWorkIsBoundedPerHit(t *testing.T) {
	t.Parallel()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: make([]byte, 64)})
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: make([]byte, 64)})
	within := base64.StdEncoding.EncodeToString(append(append([]byte{}, certificate...), key...))
	if got := scrubBase64PrivateKey(within); got != PrivateKeyMarker {
		t.Errorf("a bundle with a key after a certificate: got %.40q, want the marker", got)
	}
	many := strings.Repeat(base64PEMBegin+"x ", 4096)
	if got := scrubBase64PrivateKey(many); got != many {
		t.Errorf("short tokens that decode to no key were changed")
	}
	var filler []byte
	for len(filler) < 1<<16 {
		filler = append(filler, certificate...)
	}
	long := base64.StdEncoding.EncodeToString(filler)
	if got := scrubBase64PrivateKey(long); got != long {
		t.Errorf("a long token of certificates was changed")
	}
}

// TestScrubRemovesKeyBodyAfterAnEncodedPEMStart: key body lines written
// after a short token that starts like an encoded PEM block are still
// removed: the token does not decode to PEM text as a whole.
func TestScrubRemovesKeyBodyAfterAnEncodedPEMStart(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	key := testKeys(t)[2]
	body := keyBody(key)
	value := "ERROR bad value\n  " + base64PEMBegin + "BDRVJU\n  " + strings.Join(body, "\n  ") + "\nINFO retrying"
	got := redactor.Scrub(value)
	if leak := leakedKeyBytes(got, body); leak != "" {
		t.Errorf("%q of the key body is left in %q", leak, got)
	}
}
