package auth

import "testing"

func TestVerifyPassword(t *testing.T) {
	if !VerifyPassword("", "anything") {
		t.Error("empty stored secret means no password required")
	}

	hash, err := HashPassword("s3cret")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(hash, "s3cret") {
		t.Error("bcrypt hash should verify")
	}
	if VerifyPassword(hash, "wrong") {
		t.Error("wrong password must not verify")
	}

	// Legacy shares stored plaintext; keep accepting them during migration.
	if !VerifyPassword("legacy", "legacy") {
		t.Error("legacy plaintext should verify")
	}
	if VerifyPassword("legacy", "nope") {
		t.Error("wrong legacy plaintext must not verify")
	}
}
