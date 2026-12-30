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

// Package token makes the secrets that people hand to clients. They have a
// prefix, an id that isn't secret, and 256 random bits. Only their hash is stored.
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"strings"
)

const (
	idLength     = 12
	secretLength = 52 // 256 bits in base32
)

// New returns a new token and its id.
func New(prefix string) (token, id string) {
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // never fails
	id = strings.ToLower(rand.Text()[:idLength])
	encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	return prefix + id + "_" + strings.ToLower(encoded), id
}

// ID returns the id of a token, unless it doesn't look like one from New.
func ID(prefix, token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, prefix)
	if !ok || len(rest) != idLength+1+secretLength || rest[idLength] != '_' {
		return "", false
	}
	invalid := func(r rune) bool { return (r < 'a' || r > 'z') && (r < '2' || r > '7') }
	return rest[:idLength], !strings.ContainsFunc(rest[:idLength]+rest[idLength+1:], invalid)
}

// Hash returns what is stored of a token.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Matches tells whether hash is that of a token.
func Matches(token string, hash []byte) bool {
	return subtle.ConstantTimeCompare(Hash(token), hash) == 1
}
