package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChallengeTransportFailureRemainsReconnectable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		close     bool
		permanent bool
	}{
		{name: "connection refused", close: true},
		{name: "unavailable HTML", status: 503, body: "temporarily unavailable"},
		{name: "proxy auth required", status: 407, body: "<html>Proxy Authentication Required</html>"},
		{name: "proxy forbidden HTML", status: 403, body: "<html>Blocked by corporate proxy</html>"},
		{name: "proxy bad request HTML", status: 400, body: "<html>Bad Request</html>"},
		{name: "request timeout", status: 408, body: "timeout"},
		{name: "rate limited", status: 429, body: `{"error":"busy"}`},
		{name: "truncated challenge", status: 200, body: `{`},
		{name: "revoked key", status: 401, body: `{"error":"HIGH_SEC: revoked key"}`, permanent: true},
		{name: "invalid signature", status: 200, body: `{"nonce":"fake","sig":"fake"}`, permanent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			priv, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			pub, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
			if err != nil {
				t.Fatal(err)
			}
			claims := tokenV1Claims{V: 1, Aud: server.URL, Kid: "lab-key", Pub: b64urlEncode(pub), Iat: 1, Sec: strings.Repeat("ab", 32)}
			payload, _ := json.Marshal(claims)
			sum := sha256.Sum256(payload)
			sig, err := rsa.SignPSS(rand.Reader, priv, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: pssSaltLen})
			if err != nil {
				t.Fatal(err)
			}
			token := tokenV1Prefix + b64urlEncode(payload) + "." + b64urlEncode(sig)
			if tc.close {
				server.Close()
			}
			_, err = highSecAuthorization(context.Background(), server.URL, token)
			if err == nil {
				t.Fatal("untrusted/unavailable challenge must not authorize")
			}
			permanent := strings.Contains(err.Error(), "HIGH_SEC:")
			if permanent != tc.permanent {
				t.Fatalf("permanent=%v: %v", permanent, err)
			}
			a := &Agent{enabled: true, hubInput: server.URL, conn: "error"}
			if permanent {
				a.conn = "auth_failed"
			}
			if a.wantsReconnectLocked() == tc.permanent {
				t.Fatalf("wrong reconnect decision for %v", err)
			}
		})
	}
}

func TestHubOrigin(t *testing.T) {
	if got := hubOrigin("wss://Fleet.Ginfo.CC/v1/device"); got != "https://fleet.ginfo.cc" {
		t.Fatalf("got %q", got)
	}
	if got := hubOrigin("fleet.ginfo.cc"); got != "https://fleet.ginfo.cc" {
		t.Fatalf("got %q", got)
	}
}

func TestLegacyFlt(t *testing.T) {
	if !isLegacyFlt("flt_" + strings.Repeat("ab", 32)) {
		t.Fatal("expected legacy")
	}
	if isTokenV1("flt_" + strings.Repeat("ab", 32)) {
		t.Fatal("legacy is not v1")
	}
	if !isTokenV1("flt_1.aaa.bbb") {
		t.Fatal("expected v1")
	}
}

func TestVerifyTokenV1AndWrap(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := b64urlEncode(pubDER)
	claims := tokenV1Claims{
		V:   1,
		Aud: "https://fleet.ginfo.cc",
		Kid: "11111111-2222-4333-8444-555555555555",
		Pub: pubB64,
		Iat: 1,
		Sec: strings.Repeat("ab", 32),
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	sig, err := rsa.SignPSS(rand.Reader, priv, crypto.SHA256, sum[:], &rsa.PSSOptions{SaltLength: pssSaltLen})
	if err != nil {
		t.Fatal(err)
	}
	raw := tokenV1Prefix + b64urlEncode(payload) + "." + b64urlEncode(sig)
	got, err := verifyTokenV1(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kid != claims.Kid || got.Sec != claims.Sec || got.Aud != claims.Aud {
		t.Fatalf("claims %+v", got)
	}
	if pub := hubTokenPublic(raw); pub != tokenV1Prefix+"11111111" || pub == raw {
		t.Fatalf("public snapshot must be kid prefix, got %q", pub)
	}
	if isLegacyFlt(raw) {
		t.Fatal("v1 token must not be legacy")
	}

	wrap, err := wrapAuth(&priv.PublicKey, claims.Sec, strings.Repeat("cc", 32))
	if err != nil {
		t.Fatal(err)
	}
	ct, err := b64urlDecode(wrap)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, priv, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	var opened wrapBody
	if err := json.Unmarshal(pt, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Sec != claims.Sec || opened.Nonce != strings.Repeat("cc", 32) {
		t.Fatalf("opened %+v", opened)
	}

	msg := []byte("v1|" + claims.Aud + "|" + claims.Kid + "|nonce")
	chSum := sha256.Sum256(msg)
	chSig, err := rsa.SignPSS(rand.Reader, priv, crypto.SHA256, chSum[:], &rsa.PSSOptions{SaltLength: pssSaltLen})
	if err != nil {
		t.Fatal(err)
	}
	if !verifyChallenge(&priv.PublicKey, claims.Aud, claims.Kid, "nonce", b64urlEncode(chSig)) {
		t.Fatal("challenge sig should verify")
	}
	if verifyChallenge(&priv.PublicKey, "https://evil.example", claims.Kid, "nonce", b64urlEncode(chSig)) {
		t.Fatal("wrong aud must fail")
	}

	statement := authRevokedStatement{V: 1, Kind: "auth_revoked", Kid: claims.Kid, At: 123, Reason: "token_reset"}
	statementPayload, err := json.Marshal(statement)
	if err != nil {
		t.Fatal(err)
	}
	statementSum := sha256.Sum256(statementPayload)
	statementSig, err := rsa.SignPSS(rand.Reader, priv, crypto.SHA256, statementSum[:], &rsa.PSSOptions{SaltLength: pssSaltLen})
	if err != nil {
		t.Fatal(err)
	}
	signed := signedFleetStatement{Payload: b64urlEncode(statementPayload), Sig: b64urlEncode(statementSig)}
	var verified authRevokedStatement
	if err := verifyFleetStatement(raw, signed, &verified); err != nil {
		t.Fatal(err)
	}
	if verified != statement {
		t.Fatalf("statement %+v", verified)
	}
	agent := &Agent{
		enabled: true, hubInput: claims.Aud, hubToken: raw, authKid: claims.Kid,
		conn: "online", cfgPath: t.TempDir() + "/config.json",
	}
	if !agent.handleAuthRevoked(nil, Envelope{V: 1, Type: "auth_revoked", Body: map[string]any{
		"kid": claims.Kid, "statement": signed,
	}}) {
		t.Fatal("valid signed reset must revoke the agent")
	}
	if !agent.authRevoked || agent.conn != "auth_failed" || agent.wantsReconnectLocked() {
		t.Fatalf("revocation state revoked=%v conn=%q", agent.authRevoked, agent.conn)
	}
	signed.Payload = b64urlEncode(append(statementPayload, ' '))
	if err := verifyFleetStatement(raw, signed, &verified); err == nil {
		t.Fatal("tampered signed statement must fail")
	}
}

func TestLegacyTokenMessage(t *testing.T) {
	if !strings.HasPrefix(highSecUpgrade, "HIGH_SEC:") {
		t.Fatalf("upgrade message must be English HIGH_SEC, got %q", highSecUpgrade)
	}
}
