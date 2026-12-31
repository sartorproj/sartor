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
	"encoding/base64"
	"errors"
	"strings"

	"github.com/sartorproj/sartor/internal/seal"
)

// KeyVariable is the environment variable with the key that encrypts the URLs and
// secrets of webhooks in the database.
const KeyVariable = seal.KeyVariable

// Sealer encrypts the URLs and secrets.
type Sealer = seal.Sealer

// NewSealer returns a sealer with the key, which is 32 random bytes in base64.
func NewSealer(key string) (*Sealer, error) { return seal.New(key) }

// What is sealed. It can't be opened as anything else.
const (
	purposeURL    = "url"
	purposeSecret = "secret"
)

func about(webhook, purpose string) string { return "webhook/" + webhook + "/" + purpose }

// encrypt encrypts a value of the webhook. s is not nil.
func encrypt(s *Sealer, webhook, purpose, value string) []byte {
	encrypted, _ := s.Seal(about(webhook, purpose), []byte(value))
	return encrypted
}

func decrypt(s *Sealer, webhook, purpose string, encrypted []byte) (string, error) {
	value, err := s.Open(about(webhook, purpose), encrypted)
	if errors.Is(err, seal.ErrNoKey) {
		return "", ErrNoKey
	}
	return string(value), err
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
