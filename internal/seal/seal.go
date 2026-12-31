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

// Package seal encrypts what is secret in the database.
package seal

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"strings"
)

// KeyVariable is the environment variable with the key.
const KeyVariable = "SARTOR_ENCRYPTION_KEY"

const keyLength = 32

// ErrNoKey is the error of a nil Sealer.
var ErrNoKey = errors.New(KeyVariable + " is not set")

// Sealer encrypts what is secret, so that who can read the database, or a backup
// of it, can't use it. A nil one is for a server without a key.
type Sealer struct{ aead cipher.AEAD }

// New returns a sealer with the key, which is 32 random bytes in base64.
func New(key string) (*Sealer, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(key))
	if err != nil || len(decoded) != keyLength {
		return nil, errors.New("invalid " + KeyVariable + `: it must be 32 random bytes in base64, as "openssl rand -base64 32" prints them`)
	}
	block, err := aes.NewCipher(decoded)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return &Sealer{aead: aead}, err
}

// Seal encrypts value. about says what it is and where it belongs, such as
// "webhook/chat/url", so that it can't be opened as anything else. It is not secret,
// and must never change for what is in the database.
func (s *Sealer) Seal(about string, value []byte) ([]byte, error) {
	if s == nil {
		return nil, ErrNoKey
	}
	return s.aead.Seal(nil, nil, value, []byte(about)), nil
}

// Open decrypts what Seal returned for the same about.
func (s *Sealer) Open(about string, sealed []byte) ([]byte, error) {
	if s == nil {
		return nil, ErrNoKey
	}
	value, err := s.aead.Open(nil, nil, sealed, []byte(about))
	if err != nil {
		return nil, errors.New("it was encrypted with another " + KeyVariable)
	}
	return value, nil
}
