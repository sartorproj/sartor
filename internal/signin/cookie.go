/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package signin

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	sessionCookie = "sartor-session"
	loginCookie   = "sartor-login"
	// loginPeriod is how long somebody can take at the identity provider.
	loginPeriod = 10 * time.Minute
	maxReturn   = 2000
	// maxPending is how many sign-ins a browser can have begun, for example in several tabs, and
	// maxPendingSize how long their cookies can be together. Proxies often take only 8 KB of cookies.
	maxPending     = 5
	maxPendingSize = 5000
	// The keys for what is sealed are different, so that none can be used as another.
	sealLogin   = loginCookie
	sealIDToken = "sartor-id-token"
)

// pending is a sign-in that isn't finished. It is only in a cookie of the browser, so
// that nobody can fill the database without signing in.
type pending struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	// RequestID is the ID of a SAML AuthnRequest, for a provider with type saml.
	RequestID string `json:"i,omitempty"`
	// Session is the session that this browser had when the sign-in began, so that the new one
	// replaces it. With SAML the answer comes by POST from another site, and browsers leave the
	// session cookie out of it.
	Session string    `json:"o,omitempty"`
	Return  string    `json:"r"`
	Ends    time.Time `json:"e"`
}

func (s *settings) secure() bool { return strings.HasPrefix(s.PublicURL, "https://") }

// cookieName has a prefix with which browsers take the cookie only from this host, with
// HTTPS and for all paths.
func (s *settings) cookieName(name string) string {
	if s.secure() {
		return "__Host-" + name
	}
	return name
}

// cookie returns one that ends after age, or that removes it when age is 0.
func (s *settings) cookie(name, value string, age time.Duration) *http.Cookie {
	c := &http.Cookie{
		Name: s.cookieName(name), Value: value, Path: "/", MaxAge: int(age.Seconds()),
		Secure: s.secure(), HttpOnly: true, SameSite: http.SameSiteLaxMode,
	}
	if age <= 0 {
		c.MaxAge = -1
	}
	return c
}

func (s *settings) sealer(purpose string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, s.cookieKey, nil, purpose, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s *settings) seal(provider string, p pending) (string, error) {
	sealer, err := s.sealer(sealLogin)
	if err != nil {
		return "", err
	}
	// Browsers refuse cookies of more than 4096 bytes, and an escaped & takes six.
	var text bytes.Buffer
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(p); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealer.Seal(nil, nil, text.Bytes(), []byte(provider))), nil
}

var errNotPending = errors.New("this browser has no such sign-in, or it took too long")

// open returns the sign-in in a cookie. One that began at another provider can't be read.
func (s *settings) open(provider, value string, now time.Time) (p pending, err error) {
	sealer, err := s.sealer(sealLogin)
	if err != nil {
		return p, err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return p, errNotPending
	}
	text, err := sealer.Open(nil, nil, sealed, []byte(provider))
	if err != nil || json.Unmarshal(text, &p) != nil || !now.Before(p.Ends) {
		return pending{}, errNotPending
	}
	return p, nil
}

// pendingCookie is the name of the cookie of the sign-in with this state. Each has its own, so that
// several can go on at once.
func pendingCookie(state string) string {
	sum := sha256.Sum256([]byte(state))
	return loginCookie + "-" + hex.EncodeToString(sum[:8])
}

// find returns the sign-in at a provider that a browser has begun with this state. Nothing about
// the others of that browser matters.
func (s *settings) find(r *http.Request, provider, state string, now time.Time) (pending, error) {
	cookies := r.CookiesNamed(s.cookieName(pendingCookie(state)))
	if len(cookies) != 1 {
		return pending{}, errNotPending
	}
	begun, err := s.open(provider, cookies[0].Value, now)
	if err != nil {
		return pending{}, err
	}
	if subtle.ConstantTimeCompare([]byte(state), []byte(begun.State)) != 1 {
		return pending{}, errNotPending
	}
	return begun, nil
}

// waits tells whether a browser has begun a sign-in with SAML at a provider that can still end.
func (s *settings) waits(r *http.Request, provider string, now time.Time) bool {
	for _, c := range r.Cookies() {
		if !strings.HasPrefix(c.Name, s.cookieName(loginCookie+"-")) {
			continue
		}
		if begun, err := s.open(provider, c.Value, now); err == nil && begun.RequestID != "" {
			return true
		}
	}
	return false
}

// tooMany returns cookies that remove the oldest sign-ins of a browser, so that there is room for
// a new one with this size.
func (s *settings) tooMany(r *http.Request, size int, now time.Time) (remove []*http.Cookie) {
	type old struct {
		name string
		size int
		ends time.Time
	}
	var all []old
	for _, c := range r.Cookies() {
		name, ok := strings.CutPrefix(c.Name, s.cookieName(loginCookie+"-"))
		if !ok {
			continue
		}
		o := old{name: loginCookie + "-" + name, size: len(c.Name) + len(c.Value)}
		for _, p := range s.Providers {
			if begun, err := s.open(p.ID, c.Value, now); err == nil {
				o.ends = begun.Ends
			}
		}
		all = append(all, o)
	}
	slices.SortStableFunc(all, func(a, b old) int { return b.ends.Compare(a.ends) })
	for i, o := range all {
		if size += o.size; i >= maxPending-1 || size > maxPendingSize || o.ends.IsZero() {
			remove = append(remove, s.cookie(o.name, "", 0))
		}
	}
	return remove
}

// sealIDToken encrypts the ID token of a session. It returns nil for one that is too long to be used.
func (s *settings) sealIDToken(session, token string) ([]byte, error) {
	if len(token) > maxLogoutURL {
		return nil, nil
	}
	sealer, err := s.sealer(sealIDToken)
	if err != nil {
		return nil, err
	}
	return sealer.Seal(nil, nil, []byte(token), []byte(session)), nil
}

// openIDToken returns the ID token of a session, or nothing if there is none that can be read, for
// example because the key has changed since.
func (s *settings) openIDToken(session string, sealed []byte) string {
	sealer, err := s.sealer(sealIDToken)
	if err != nil {
		return ""
	}
	token, err := sealer.Open(nil, nil, sealed, []byte(session))
	if err != nil {
		return ""
	}
	return string(token)
}

func newPending(back string, now time.Time) pending {
	return pending{State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text(), Return: back, Ends: now.Add(loginPeriod)}
}

// localPath tells whether a browser stays on this address with path. Browsers take a
// backslash for a slash, and leave out tabs and line breaks.
func localPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && len(path) <= maxReturn && utf8.ValidString(path) &&
		!strings.ContainsFunc(path, func(r rune) bool { return r == '\\' || unicode.IsControl(r) || unicode.IsSpace(r) })
}
