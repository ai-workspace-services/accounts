package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
)

func TestGoogleOIDCVerifiesIdentity(t *testing.T) {
	const clientID = "example-google-client"
	const issuer = "https://accounts.google.com"
	const state = "fixture-state"
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: private}, nil)
	if err != nil {
		t.Fatal(err)
	}
	provider := NewGoogleProvider(clientID, "fixture", "https://accounts.example.invalid/callback")
	provider.verifier = oidc.NewVerifier(issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&private.PublicKey}}, &oidc.Config{ClientID: clientID})
	target, err := url.Parse(provider.AuthCodeURL(state))
	if err != nil || !strings.Contains(target.Query().Get("scope"), "openid") || target.Query().Get("nonce") != googleNonce(state) {
		t.Fatal("authorization URL missing OIDC scope or nonce")
	}
	cases := []struct {
		name, issuer, audience, nonce string
		expiry                        time.Duration
		verified                      bool
		want                          bool
	}{
		{"valid", issuer, clientID, googleNonce(state), time.Hour, true, true},
		{"nonce mismatch", issuer, clientID, googleNonce("another"), time.Hour, true, false},
		{"wrong issuer", "https://other.example", clientID, googleNonce(state), time.Hour, true, false},
		{"wrong audience", issuer, "other", googleNonce(state), time.Hour, true, false},
		{"expired", issuer, clientID, googleNonce(state), -time.Hour, true, false},
		{"email unverified", issuer, clientID, googleNonce(state), time.Hour, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := jwt.Signed(signer).Claims(map[string]any{
				"iss": tc.issuer, "aud": tc.audience, "sub": "stable-google-subject", "nonce": tc.nonce,
				"email": "friend@example.invalid", "email_verified": tc.verified, "iat": time.Now().Unix(), "exp": time.Now().Add(tc.expiry).Unix(),
			}).Serialize()
			if err != nil {
				t.Fatal(err)
			}
			profile, err := provider.FetchProfileWithState(context.Background(), (&oauth2.Token{}).WithExtra(map[string]any{"id_token": raw}), state)
			if tc.want {
				if err != nil || profile.ID != "stable-google-subject" || !profile.Verified {
					t.Fatalf("profile=%+v err=%v", profile, err)
				}
			} else if err == nil {
				t.Fatal("accepted invalid ID token")
			}
		})
	}
	if _, err := provider.FetchProfileWithState(context.Background(), &oauth2.Token{}, state); err == nil {
		t.Fatal("accepted token response missing ID token")
	}
}
