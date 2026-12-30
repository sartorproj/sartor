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

package webhook

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
	"strings"
)

// KeyVariable is the environment variable with the key that encrypts the URLs and
// secrets of webhooks in the database.
const KeyVariable = "SARTOR_ENCRYPTION_KEY"

const keyLength = 32

// Sealer encrypts what is secret, so that who can read the database, or a backup
// of it, can't use it.
type Sealer struct{ aead cipher.AEAD }

// NewSealer returns a sealer with the key, which is 32 random bytes in base64.
func NewSealer(key string) (*Sealer, error) {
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

// What is sealed. It can't be opened as anything else.
const (
	purposeURL    = "url"
	purposeSecret = "secret"
)

func about(webhook, purpose string) []byte { return []byte("webhook/" + webhook + "/" + purpose) }

func (s *Sealer) seal(webhook, purpose, value string) []byte {
	return s.aead.Seal(nil, nil, []byte(value), about(webhook, purpose))
}

func (s *Sealer) open(webhook, purpose string, sealed []byte) (string, error) {
	if s == nil {
		return "", ErrNoKey
	}
	value, err := s.aead.Open(nil, nil, sealed, about(webhook, purpose))
	if err != nil {
		return "", errors.New("it was encrypted with another " + KeyVariable)
	}
	return string(value), nil
}

const secretPrefix = "whsec_"

func parseSecret(secret string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(secret, secretPrefix)
	key, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(key) < 24 || len(key) > 64 {
		return nil, invalidf("the secret must be %s followed by 24 to 64 random bytes in base64", secretPrefix)
	}
	return key, nil
}
