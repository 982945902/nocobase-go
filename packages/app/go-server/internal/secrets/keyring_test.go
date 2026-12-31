package secrets

import (
	"errors"
	"strings"
	"testing"

	"nocobase.local/server/internal/config"
)

func TestOpenNodeEnvelopeAfterRotation(t *testing.T) {
	const nodeEnvelope = "nbs1.1.AAECAwQFBgcICQoL.gZ-PSA_CG-GS5yEEG4-GEg.gBWdAcCDmIGbIKaCrK9-ZZ4"
	aad := []string{"<>&\u2028\u2029", "\"\\\x00"}
	keyring, err := New([]config.SecretKey{
		{Version: 2, Key: strings.Repeat("cd", 32)},
		{Version: 1, Key: strings.Repeat("ab", 32)},
	}, "interop")
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := keyring.Open(nodeEnvelope, aad...)
	if err != nil || plaintext != "fixture text 😀" {
		t.Fatalf("opening Node envelope: %v", err)
	}
	if _, err := keyring.Open(nodeEnvelope, "another record"); !errors.Is(err, ErrAuthentication) {
		t.Fatalf("wrong AAD returned %v", err)
	}
	envelope, err := keyring.Seal("", aad...)
	if err != nil || !strings.HasPrefix(envelope, "nbs1.2.") {
		t.Fatalf("sealing with current version: %v", err)
	}
	if plaintext, err := keyring.Open(envelope, aad...); err != nil || plaintext != "" {
		t.Fatalf("opening an empty value: %v", err)
	}
}
