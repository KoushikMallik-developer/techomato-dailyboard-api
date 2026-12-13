package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func newKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return k, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

type tok struct {
	kid, aud, iss, sub string
	iat, exp, auth     time.Time
	method             jwt.SigningMethod
	key                any
}

func (x tok) sign(t *testing.T) string {
	t.Helper()
	j := jwt.NewWithClaims(x.method, jwt.MapClaims{
		"aud": x.aud, "iss": x.iss, "sub": x.sub, "iat": x.iat.Unix(), "exp": x.exp.Unix(), "auth_time": x.auth.Unix(),
		"email": "a@b.c", "email_verified": true, "firebase": map[string]any{"sign_in_provider": "password"},
	})
	j.Header["kid"] = x.kid
	s, err := j.SignedString(x.key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestVerify(t *testing.T) {
	key, cert := newKey(t)
	other, _ := newKey(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		json.NewEncoder(w).Encode(map[string]string{"k1": cert}) //nolint:errcheck
	}))
	defer srv.Close()
	now := time.Now()
	f := NewFirebase("proj")
	f.CertsURL = srv.URL
	good := tok{kid: "k1", aud: "proj", iss: "https://securetoken.google.com/proj", sub: "user1", iat: now.Add(-time.Minute), exp: now.Add(time.Hour), auth: now.Add(-time.Minute), method: jwt.SigningMethodRS256, key: key}

	u, err := f.Verify(context.Background(), good.sign(t))
	if err != nil {
		t.Fatalf("good token refused: %v", err)
	}
	if u.UID != "user1" || !u.Verified || u.Email != "a@b.c" || u.Provider != "password" {
		t.Fatalf("wrong user %+v", u)
	}
	if _, err := f.Verify(context.Background(), good.sign(t)); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("keys fetched %d times, want 1 (cached)", hits.Load())
	}

	bad := map[string]tok{}
	b := good
	b.aud = "other"
	bad["wrong project"] = b
	b = good
	b.iss = "https://securetoken.google.com/other"
	bad["wrong issuer"] = b
	b = good
	b.exp = now.Add(-time.Hour)
	bad["expired"] = b
	b = good
	b.sub = ""
	bad["no subject"] = b
	b = good
	b.key = other
	bad["wrong key"] = b
	b = good
	b.kid = "nope"
	bad["unknown kid"] = b
	b = good
	b.auth = now.Add(time.Hour)
	bad["auth in future"] = b
	b = good
	b.method, b.key = jwt.SigningMethodHS256, []byte("secret")
	bad["hmac"] = b
	for name, x := range bad {
		if _, err := f.Verify(context.Background(), x.sign(t)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
	if _, err := f.Verify(context.Background(), "garbage"); !errors.Is(err, ErrInvalid) {
		t.Errorf("garbage accepted")
	}
}
