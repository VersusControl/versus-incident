package redaction

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"testing"
)

// fixedBytes returns n bytes derived from seed alone, so every run of the
// tests sees the same key material.
func fixedBytes(seed string, n int) []byte {
	var out []byte
	for counter := 0; len(out) < n; counter++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", seed, counter)))
		out = append(out, sum[:]...)
	}
	return out[:n]
}

// fixedECKey returns the same EC P-256 key on every run.
func fixedECKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), fixedBytes("ec p-256 key", 32))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

var (
	rsaKeyOnce  sync.Once
	rsaKeyFixed *rsa.PrivateKey
	rsaKeyErr   error
)

// fixedRSAKey returns the same RSA 2048 key on every run, built from two
// primes found by searching up from fixed odd numbers.
func fixedRSAKey(t testing.TB) *rsa.PrivateKey {
	t.Helper()
	rsaKeyOnce.Do(func() {
		exponent := big.NewInt(65537)
		one := big.NewInt(1)
		prime := func(seed string) *big.Int {
			bytes := fixedBytes(seed, 128)
			bytes[0] |= 0xc0
			bytes[127] |= 1
			candidate := new(big.Int).SetBytes(bytes)
			for {
				if candidate.ProbablyPrime(20) && new(big.Int).GCD(nil, nil, exponent, new(big.Int).Sub(candidate, one)).Cmp(one) == 0 {
					return candidate
				}
				candidate.Add(candidate, big.NewInt(2))
			}
		}
		p, q := prime("rsa prime p"), prime("rsa prime q")
		phi := new(big.Int).Mul(new(big.Int).Sub(p, one), new(big.Int).Sub(q, one))
		key := &rsa.PrivateKey{
			PublicKey: rsa.PublicKey{N: new(big.Int).Mul(p, q), E: 65537},
			D:         new(big.Int).ModInverse(exponent, phi),
			Primes:    []*big.Int{p, q},
		}
		key.Precompute()
		rsaKeyFixed, rsaKeyErr = key, key.Validate()
	})
	if rsaKeyErr != nil {
		t.Fatal(rsaKeyErr)
	}
	return rsaKeyFixed
}

// testKey is a PEM private key as a program prints it, one line per entry.
type testKey struct {
	name  string
	lines []string
}

// testKeys builds one key of each format the redactor must cover: EC P-256
// as PKCS#8 and SEC1, RSA 2048 as PKCS#1, PKCS#8 and legacy encrypted PEM
// with Proc-Type headers, OpenSSH (wrapped at 70) and a MIME encoder's
// 76-character lines.
func testKeys(t testing.TB) []testKey {
	t.Helper()
	ecKey, rsaKey := fixedECKey(t), fixedRSAKey(t)
	ecPKCS8, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	ecSEC1, err := x509.MarshalECPrivateKey(ecKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaPKCS8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatal(err)
	}
	rsaPKCS1 := x509.MarshalPKCS1PrivateKey(rsaKey)
	encoded := func(block *pem.Block) []string {
		return strings.Split(strings.TrimSuffix(string(pem.EncodeToMemory(block)), "\n"), "\n")
	}
	wrapped := func(kind string, data []byte, width int) []string {
		text := base64.StdEncoding.EncodeToString(data)
		lines := []string{"-----BEGIN " + kind + "-----"}
		for len(text) > width {
			lines, text = append(lines, text[:width]), text[width:]
		}
		return append(lines, text, "-----END "+kind+"-----")
	}
	return []testKey{
		{"EC P-256 PKCS#8", encoded(&pem.Block{Type: "PRIVATE KEY", Bytes: ecPKCS8})},
		{"EC P-256 SEC1", encoded(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecSEC1})},
		{"RSA 2048 PKCS#1", encoded(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: rsaPKCS1})},
		{"RSA 2048 PKCS#8", encoded(&pem.Block{Type: "PRIVATE KEY", Bytes: rsaPKCS8})},
		{"RSA 2048 legacy encrypted", encoded(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: rsaPKCS1, Headers: map[string]string{
			"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-128-CBC,8D2F7A31C0E94B6A1F3D5C7E9A0B2D4F",
		}})},
		{"OpenSSH", wrapped("OPENSSH PRIVATE KEY", append(ecPKCS8, rsaPKCS1[:280]...), 70)},
		{"MIME 76", wrapped("PRIVATE KEY", ecPKCS8, 76)},
	}
}

// keyBody returns the base64 lines of a key: every line between its BEGIN
// and END lines that is not a header or blank.
func keyBody(key testKey) []string {
	var body []string
	for _, line := range key.lines[1 : len(key.lines)-1] {
		if line != "" && !strings.Contains(line, ":") {
			body = append(body, line)
		}
	}
	return body
}

// leakedKeyBytes returns the first piece of a key body found in text: any
// 12 characters in a row of a body line, or a whole shorter line.
func leakedKeyBytes(text string, body []string) string {
	for _, line := range body {
		if len(line) < 12 {
			if strings.Contains(text, "\n"+line) || strings.Contains(text, " "+line) || strings.Contains(text, "\t"+line) {
				return line
			}
			continue
		}
		for start := 0; start+12 <= len(line); start++ {
			if strings.Contains(text, line[start:start+12]) {
				return line[start : start+12]
			}
		}
	}
	return ""
}

// TestScrubRemovesKeyBodyAfterItsScrubbedBeginLine scrubs a key one line at a
// time, as the log reads do, then scrubs the lines joined into one entry
// under the error line that printed them: no byte of the body is left.
func TestScrubRemovesKeyBodyAfterItsScrubbedBeginLine(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	for _, key := range testKeys(t) {
		body := keyBody(key)
		for _, indent := range []string{"", "  ", "\t"} {
			for _, eol := range []string{"\n", "\r\n"} {
				entry := []string{"ERROR failed to load TLS config:"}
				for _, line := range key.lines {
					entry = append(entry, redactor.Scrub(indent+line))
				}
				for _, tail := range []string{"", eol + "  at main.load(main.go:12)"} {
					joined := strings.Join(entry, eol) + tail
					got := redactor.Scrub(joined)
					if leak := leakedKeyBytes(got, body); leak != "" {
						t.Errorf("%s indent=%q eol=%q: %q of the key body is left in %q", key.name, indent, eol, leak, got)
					}
					want := "ERROR failed to load TLS config:" + eol + indent + PrivateKeyMarker + tail
					if got != want {
						t.Errorf("%s indent=%q eol=%q: Scrub = %q, want %q", key.name, indent, eol, got, want)
					}
				}
			}
		}
	}
}

// TestScrubRemovesKeyBodyWithoutItsBeginLine covers an entry that holds the
// body of a key but not its BEGIN line, as when the BEGIN line started an
// entry of its own: the body and END line become one marker.
func TestScrubRemovesKeyBodyWithoutItsBeginLine(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	for _, key := range testKeys(t) {
		body := keyBody(key)
		if len(body) < 3 {
			t.Fatalf("%s: %d body lines, want a key of three or more", key.name, len(body))
		}
		for _, eol := range []string{"\n", "\r\n"} {
			joined := "ERROR failed to load TLS config:" + eol + "  " + strings.Join(body, eol+"  ") + eol + "  " + key.lines[len(key.lines)-1] + eol + "next"
			got := redactor.Scrub(joined)
			if leak := leakedKeyBytes(got, body); leak != "" {
				t.Errorf("%s eol=%q: %q of the key body is left in %q", key.name, eol, leak, got)
			}
			if want := "ERROR failed to load TLS config:" + eol + "  " + PrivateKeyMarker + eol + "next"; got != want {
				t.Errorf("%s eol=%q: Scrub = %q, want %q", key.name, eol, got, want)
			}
		}
	}
}

// TestScrubRemovesPrivateKeyEndLine covers the END line alone, as a key
// printed one log line at a time leaves it.
func TestScrubRemovesPrivateKeyEndLine(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	for _, kind := range []string{"PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY", "OPENSSH PRIVATE KEY", "ENCRYPTED PRIVATE KEY"} {
		if got := redactor.Scrub("  -----END " + kind + "-----"); got != "  "+PrivateKeyMarker {
			t.Errorf("END %s: Scrub = %q", kind, got)
		}
	}
	for _, kept := range []string{"-----END CERTIFICATE-----", "-----END PUBLIC KEY-----"} {
		if got := redactor.Scrub(kept); got != kept {
			t.Errorf("Scrub(%q) = %q, want it kept", kept, got)
		}
	}
}

// TestScrubKeepsBase64OutsideAKey pins the false-positive bound: outside the
// lines after a private key marker, only two or more base64 lines in a row
// at one wrap width (64, 70 or 76) that each mix upper case, lower case and
// digits are taken for a key. A hash, a single token line, a stack trace and
// short words after a marker are kept.
func TestScrubKeepsBase64OutsideAKey(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	hex64 := strings.Repeat("0123456789abcdef", 4)
	for _, value := range []string{
		keyLine64,
		"  " + keyLine64,
		"upload ok\n  " + keyLine64 + "\ndone",
		"digest\n" + hex64 + "\n" + hex64 + "\nend",
		"payload\n" + strings.Repeat("QUJD", 16) + "\n" + strings.Repeat("QUJD", 16) + "\nend",
		"checksums\nn4bQgYhMfWWaL+qgxVrQFaO/TxsrC4Is0V1sFbDwCgg=\nLCa0a2j/xo/5m0U8HTBBNBNCLXBkg7+g+YpeiGJm564=",
		"ERROR request failed\njava.lang.IllegalStateException: order 42\n\tat com.example.Api.handle(Api.java:88)\n\tat java.base/java.lang.Thread.run(Thread.java:833)",
		"Traceback (most recent call last):\n  File \"app.py\", line 3, in <module>\n    main()\nValueError: bad input",
		"ERROR key rejected " + PrivateKeyMarker + "\nDone\nRetrying in 5s",
		"loaded " + PrivateKeyMarker + "\nReloaded\nnext",
	} {
		if got := redactor.Scrub(value); got != value {
			t.Errorf("Scrub(%q) = %q, want it unchanged", value, got)
		}
	}
}

// wrappedKeyLines prints data as a PEM block of kind with its body wrapped
// at width, or on one line when width is 0.
func wrappedKeyLines(kind string, data []byte, width int) []string {
	text := base64.StdEncoding.EncodeToString(data)
	lines := []string{"-----BEGIN " + kind + "-----"}
	for width > 0 && len(text) > width {
		lines, text = append(lines, text[:width]), text[width:]
	}
	return append(lines, text, "-----END "+kind+"-----")
}

// TestScrubRemovesKeyBodyWrappedAtAnyWidth covers keys whose body is not
// wrapped at 64, 70 or 76: wrapped at 60, 72 or 80, or the whole body on one
// line. After the BEGIN line became the marker, every body line goes.
func TestScrubRemovesKeyBodyWrappedAtAnyWidth(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	der, err := x509.MarshalPKCS8PrivateKey(fixedECKey(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, width := range []int{60, 72, 80, 0} {
		key := testKey{name: "PKCS#8", lines: wrappedKeyLines("PRIVATE KEY", der, width)}
		body := keyBody(key)
		for _, indent := range []string{"", "  ", "\t"} {
			entry := []string{"ERROR failed to load TLS config:"}
			for _, line := range key.lines {
				entry = append(entry, redactor.Scrub(indent+line))
			}
			got := redactor.Scrub(strings.Join(entry, "\n") + "\nINFO retrying")
			if leak := leakedKeyBytes(got, body); leak != "" {
				t.Errorf("width=%d indent=%q: %q of the key body is left in %q", width, indent, leak, got)
			}
			if want := "ERROR failed to load TLS config:\n" + indent + PrivateKeyMarker + "\nINFO retrying"; got != want {
				t.Errorf("width=%d indent=%q: Scrub = %q, want %q", width, indent, got, want)
			}
		}
	}
}

// TestScrubKeepsPublicPEMBlocks: the base64 lines of a certificate or a
// public key are kept as written, even at a key's wrap width, while a key
// body after the block's END line, or after a block whose END line never
// came, is still removed.
func TestScrubKeepsPublicPEMBlocks(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	data := make([]byte, 48*3+20)
	for index := range data {
		data[index] = byte(index*37 + 11)
	}
	certificate := wrappedKeyLines("CERTIFICATE", data, 64)
	publicKey := wrappedKeyLines("PUBLIC KEY", data[:96], 64)
	for _, line := range append(certificate[1:4:4], publicKey[1:3]...) {
		if !mixedBase64(line) {
			t.Fatalf("block line %q does not look like key material; the test would not reach the bare body rule", line)
		}
	}
	for _, indent := range []string{"", "  "} {
		block := func(lines []string) string { return indent + strings.Join(lines, "\n"+indent) }
		kept := "ERROR x509: unknown authority, chain:\n" + block(certificate) + "\n" + block(publicKey) + "\nINFO retrying"
		if got := redactor.Scrub(kept); got != kept {
			t.Errorf("indent=%q: Scrub = %q, want it unchanged", indent, got)
		}
		bare := indent + keyLine64 + "\n" + indent + keyLine64
		for _, value := range []string{
			block(certificate) + "\n" + bare + "\nnext",
			block(certificate[:3]) + "\nchain cut here\n" + bare + "\nnext",
		} {
			got := redactor.Scrub(value)
			if strings.Contains(got, keyLine64) {
				t.Errorf("indent=%q: Scrub(%q) = %q keeps the key body after the block", indent, value, got)
			}
			if !strings.Contains(got, certificate[1]) {
				t.Errorf("indent=%q: Scrub(%q) = %q lost the certificate", indent, value, got)
			}
		}
	}
}

// pgpKeyLines prints a PGP private key block as BouncyCastle writes it: the
// BEGIN line, a Version armor header, a blank line, a body wrapped at 64,
// the checksum line and the END line.
func pgpKeyLines(t testing.TB) ([]string, []string) {
	t.Helper()
	data := fixedBytes("pgp private key body", 400)
	body := wrappedKeyLines("PGP PRIVATE KEY BLOCK", data, 64)
	body = body[1 : len(body)-1]
	lines := append([]string{"-----BEGIN PGP PRIVATE KEY BLOCK-----", "Version: BCPG v1.70", ""}, body...)
	return append(lines, "=Xq1T", "-----END PGP PRIVATE KEY BLOCK-----"), body
}

// TestScrubRemovesPGPKeyWithArmorHeaders: the armor header and blank line
// after a PGP BEGIN line belong to the key, so the body after them and the
// checksum line are removed with it.
func TestScrubRemovesPGPKeyWithArmorHeaders(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	lines, body := pgpKeyLines(t)
	for _, indent := range []string{"", "  "} {
		entry := []string{"ERROR failed to import the signing key:"}
		for _, line := range lines {
			entry = append(entry, redactor.Scrub(indent+line))
		}
		got := redactor.Scrub(strings.Join(entry, "\n") + "\nINFO retrying")
		if leak := leakedKeyBytes(got, body); leak != "" {
			t.Errorf("indent=%q: %q of the key body is left in %q", indent, leak, got)
		}
		if want := "ERROR failed to import the signing key:\n" + indent + PrivateKeyMarker + "\nINFO retrying"; got != want {
			t.Errorf("indent=%q: Scrub = %q, want %q", indent, got, want)
		}
	}
}

// TestScrubRemovesKeyBodyUnderAPublicLabel: a key body between a public
// BEGIN line and a private key END line, or an END line whose label is not
// the BEGIN line's, is not passed through as a public block.
func TestScrubRemovesKeyBodyUnderAPublicLabel(t *testing.T) {
	t.Parallel()
	redactor := newTestRedactor(t, false, nil)
	key := testKeys(t)[2]
	body := keyBody(key)
	for _, end := range []string{"-----END PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----", "-----END PUBLIC KEY-----"} {
		for _, perLine := range []bool{false, true} {
			lines := append([]string{"ERROR bad bundle:", "-----BEGIN CERTIFICATE-----"}, body...)
			lines = append(lines, end, "INFO retrying")
			if perLine {
				for index, line := range lines {
					lines[index] = redactor.Scrub(line)
				}
			}
			got := redactor.Scrub(strings.Join(lines, "\n"))
			if leak := leakedKeyBytes(got, body); leak != "" {
				t.Errorf("end=%q per line=%v: %q of the key body is left in %q", end, perLine, leak, got)
			}
			if !strings.HasPrefix(got, "ERROR bad bundle:\n-----BEGIN CERTIFICATE-----\n") || !strings.HasSuffix(got, "\nINFO retrying") {
				t.Errorf("end=%q per line=%v: Scrub = %q, want the lines around the key kept", end, perLine, got)
			}
		}
	}
}

// encodedBeginLines returns about size bytes of short lines that each hold
// the base64 start of a PEM block, as one long token wrapped at width that
// decodes to no PEM text.
func encodedBeginLines(size, width int) string {
	text := strings.Repeat(base64PEMBegin, size/len(base64PEMBegin)+1)[:size]
	var lines []string
	for ; text != ""; text = text[min(width, len(text)):] {
		lines = append(lines, text[:min(width, len(text))])
	}
	return strings.Join(lines, "\n")
}

// TestScrubPrivateKeyBodyWorkIsLinear: a long token wrapped over many short
// lines that each start like an encoded PEM block is walked once, not once
// from each of its lines, so four times the value costs about four times the
// work.
func TestScrubPrivateKeyBodyWorkIsLinear(t *testing.T) {
	t.Parallel()
	for _, width := range []int{16, 76} {
		var work [2]int
		for index, size := range []int{32 << 10, 128 << 10} {
			value := encodedBeginLines(size, width)
			// At 76 the lines are wrapped as a key body is, and become the
			// marker; at 16 they are kept.
			if got := scrubPrivateKeyBodyCounting(value, &work[index]); width == 16 && got != value {
				t.Fatalf("width %d: a token that decodes to no key was changed", width)
			}
		}
		if work[1] > 5*work[0] {
			t.Errorf("width %d: work grew from %d to %d for four times the value, want at most about four times", width, work[0], work[1])
		}
	}
}

// BenchmarkScrubPrivateKeyBodyShortEncodedLines measures the rule on 1 MiB
// and 4 MiB of 16-character lines that each hold the base64 start of a PEM
// block.
func BenchmarkScrubPrivateKeyBodyShortEncodedLines(b *testing.B) {
	for _, size := range []int{1 << 20, 4 << 20} {
		value := encodedBeginLines(size, 16)
		b.Run(fmt.Sprintf("%dMiB", size>>20), func(b *testing.B) {
			b.SetBytes(int64(len(value)))
			for b.Loop() {
				scrubPrivateKeyBody(value)
			}
		})
	}
}
