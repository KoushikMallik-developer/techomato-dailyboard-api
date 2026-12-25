// Package auth checks Firebase ID tokens, the proof of sign-in the phone sends with each request.
// It follows Firebase's documented rules for verifying ID tokens with a third-party JWT library,
// so the service needs no service account just to check who is calling.
package auth

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// GoogleCertsURL lists the public keys that sign Firebase ID tokens.
const GoogleCertsURL = "https://www.googleapis.com/robot/v1/metadata/x509/securetoken@system.gserviceaccount.com"

// User is who a valid token belongs to.
type User struct {
	UID      string
	Email    string
	Verified bool      // email_verified claim
	Provider string    // firebase.sign_in_provider, e.g. password or google.com
	SignedIn time.Time // auth_time claim: when the password or Google sign-in happened, kept across token refreshes
}

// Verifier checks tokens. It is safe for concurrent use.
type Verifier interface {
	Verify(ctx context.Context, token string) (User, error)
}

// ErrInvalid is returned for any token that must be refused.
var ErrInvalid = errors.New("invalid token")

// Firebase verifies tokens for one Firebase project.
type Firebase struct {
	ProjectID string
	CertsURL  string
	Client    *http.Client
	Now       func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	expires time.Time
	fetched time.Time // last fetch attempt, so unknown key ids cannot make us call Google on every request
}

// NewFirebase returns a verifier for the project.
func NewFirebase(projectID string) *Firebase {
	return &Firebase{ProjectID: projectID, CertsURL: GoogleCertsURL, Client: &http.Client{Timeout: 10 * time.Second}, Now: time.Now}
}

type claims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	AuthTime      int64  `json:"auth_time"`
	Firebase      struct {
		SignInProvider string `json:"sign_in_provider"`
	} `json:"firebase"`
	jwt.RegisteredClaims
}

// Verify checks signature, project, issuer, times and subject.
func (f *Firebase) Verify(ctx context.Context, token string) (User, error) {
	now := f.Now()
	var c claims
	p := jwt.NewParser(
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithAudience(f.ProjectID),
		jwt.WithIssuer("https://securetoken.google.com/"+f.ProjectID),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(30*time.Second),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	_, err := p.ParseWithClaims(token, &c, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		if kid == "" {
			return nil, errors.New("no key id")
		}
		return f.key(ctx, kid)
	})
	if err != nil {
		return User{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if c.Subject == "" || len(c.Subject) > 128 {
		return User{}, fmt.Errorf("%w: bad subject", ErrInvalid)
	}
	if c.AuthTime == 0 || time.Unix(c.AuthTime, 0).After(now.Add(30*time.Second)) {
		return User{}, fmt.Errorf("%w: bad auth_time", ErrInvalid)
	}
	return User{UID: c.Subject, Email: c.Email, Verified: c.EmailVerified, Provider: c.Firebase.SignInProvider, SignedIn: time.Unix(c.AuthTime, 0)}, nil
}

// key returns the public key for kid, refreshing the cached set when it has expired or the kid is new.
func (f *Firebase) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k, ok := f.keys[kid]; ok && f.Now().Before(f.expires) {
		return k, nil
	}
	if f.Now().Before(f.expires) && f.Now().Sub(f.fetched) < time.Minute {
		return nil, errors.New("unknown key id")
	}
	f.fetched = f.Now()
	if err := f.refresh(ctx); err != nil {
		if k, ok := f.keys[kid]; ok { // Google unreachable: keep using a key we already trust
			return k, nil
		}
		return nil, err
	}
	if k, ok := f.keys[kid]; ok {
		return k, nil
	}
	return nil, errors.New("unknown key id")
}

var maxAge = regexp.MustCompile(`max-age=(\d+)`)

func (f *Firebase) refresh(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.CertsURL, nil)
	if err != nil {
		return err
	}
	res, err := f.Client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch signing keys: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch signing keys: status %d", res.StatusCode)
	}
	var certs map[string]string
	if err := json.NewDecoder(res.Body).Decode(&certs); err != nil {
		return fmt.Errorf("read signing keys: %w", err)
	}
	keys := make(map[string]*rsa.PublicKey, len(certs))
	for kid, c := range certs {
		block, _ := pem.Decode([]byte(c))
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if k, ok := cert.PublicKey.(*rsa.PublicKey); ok {
			keys[kid] = k
		}
	}
	if len(keys) == 0 {
		return errors.New("no usable signing keys")
	}
	ttl := time.Hour
	if m := maxAge.FindStringSubmatch(res.Header.Get("Cache-Control")); m != nil {
		if s, err := strconv.Atoi(m[1]); err == nil && s > 0 {
			ttl = time.Duration(s) * time.Second
		}
	}
	f.keys, f.expires = keys, f.Now().Add(ttl)
	return nil
}
