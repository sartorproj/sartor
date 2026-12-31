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
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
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
)

// pending is a sign-in that isn't finished. It is only in a cookie of the browser, so
// that nobody can fill the database without signing in.
type pending struct {
	State    string    `json:"s"`
	Nonce    string    `json:"n"`
	Verifier string    `json:"v"`
	Return   string    `json:"r"`
	Ends     time.Time `json:"e"`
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

func (s *settings) sealer() (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, s.cookieKey, nil, loginCookie, 32)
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
	sealer, err := s.sealer()
	if err != nil {
		return "", err
	}
	text, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealer.Seal(nil, nil, text, []byte(provider))), nil
}

var errNotPending = errors.New("this browser has no such sign-in, or it took too long")

// open returns the sign-in in a cookie. One that began at another provider can't be read.
func (s *settings) open(provider, value string, now time.Time) (p pending, err error) {
	sealer, err := s.sealer()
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

func newPending(back string, now time.Time) pending {
	return pending{State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text(), Return: back, Ends: now.Add(loginPeriod)}
}

// localPath tells whether a browser stays on this address with path. Browsers take a
// backslash for a slash, and leave out tabs and line breaks.
func localPath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") && len(path) <= maxReturn && utf8.ValidString(path) &&
		!strings.ContainsFunc(path, func(r rune) bool { return r == '\\' || unicode.IsControl(r) || unicode.IsSpace(r) })
}
