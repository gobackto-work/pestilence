package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestRevocationVerifierRequiresDistinctKeyAndAudience(t *testing.T) {
	key, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	user, err := NewVerifier(key, Issuer, Audience, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRevocationVerifier(key, user); err == nil {
		t.Fatal("accepted user signing key for revocation")
	}
	user, err = NewVerifier(key, Issuer, RevocationAudience, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRevocationVerifier(other, user); err == nil {
		t.Fatal("accepted revocation audience for user assertions")
	}
}

func TestRevocationVerifierRequiresShortDatedServiceAssertion(t *testing.T) {
	key, service, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	userKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	user, err := NewVerifier(userKey, Issuer, Audience, 0)
	if err != nil {
		t.Fatal(err)
	}
	revoker, err := NewRevocationVerifier(key, user)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	for _, tc := range []struct {
		name   string
		issued *jwt.NumericDate
		expiry time.Time
		aud    jwt.ClaimStrings
		valid  bool
	}{
		{"short-lived", jwt.NewNumericDate(now), now.Add(120 * time.Second), jwt.ClaimStrings{RevocationAudience}, true},
		{"no issued-at", nil, now.Add(time.Minute), jwt.ClaimStrings{RevocationAudience}, false},
		{"too long", jwt.NewNumericDate(now), now.Add(121 * time.Second), jwt.ClaimStrings{RevocationAudience}, false},
		{"other audience", jwt.NewNumericDate(now), now.Add(time.Minute), jwt.ClaimStrings{RevocationAudience, Audience}, false},
		{"expired", jwt.NewNumericDate(now.Add(-3 * time.Minute)), now.Add(-2 * time.Minute), jwt.ClaimStrings{RevocationAudience}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := jwt.RegisteredClaims{Issuer: Issuer, Subject: RevocationSubject, Audience: tc.aud, IssuedAt: tc.issued, ExpiresAt: jwt.NewNumericDate(tc.expiry)}
			token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(service)
			if err != nil {
				t.Fatal(err)
			}
			err = revoker.Verify(token)
			if (tc.valid && err != nil) || (!tc.valid && !errors.Is(err, ErrUnauthorized)) {
				t.Fatalf("valid=%t, verification=%v", tc.valid, err)
			}
		})
	}
}
