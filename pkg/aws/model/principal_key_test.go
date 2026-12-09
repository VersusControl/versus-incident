package model

import (
	"regexp"
	"testing"
)

// A principal's key is a keyed hash: the same under one secret, different
// under another, 24 hex characters, and never the plain hash of the ARN.
func TestPrincipalKeyIsKeyed(t *testing.T) {
	const arn = "arn:aws:iam::123400000099:user/jane@example.com"
	t.Cleanup(func() { SetPrincipalKeySecret(nil) })
	SetPrincipalKeySecret([]byte("first-deployment-secret-32-bytes"))
	first := PrincipalKey(arn)
	if first != PrincipalKey(arn) || !regexp.MustCompile(`^[0-9a-f]{24}$`).MatchString(first) {
		t.Fatalf("key %q; want 24 hex characters, stable", first)
	}
	SetPrincipalKeySecret([]byte("other-deployment-secret-32-bytes"))
	if PrincipalKey(arn) == first {
		t.Fatal("another deployment's secret gives the same key")
	}
	// No secret loaded: no key at all, never an unkeyed hash.
	SetPrincipalKeySecret(nil)
	if key := PrincipalKey(arn); key != "" {
		t.Fatalf("key without a secret = %q; want none", key)
	}
}
