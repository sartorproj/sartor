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

package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSealer(t *testing.T) {
	key := bytes.Repeat([]byte{7}, keyLength)
	s, err := New(" " + base64.StdEncoding.EncodeToString(key) + "\n")
	require.NoError(t, err)

	// This is how webhooks have always been stored.
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := bytes.Repeat([]byte{1}, aead.NonceSize())
	stored := aead.Seal(nonce, nonce, []byte("https://example.com"), []byte("webhook/chat/url"))
	value, err := s.Open("webhook/chat/url", stored)
	require.NoError(t, err)
	assert.Equal(t, "https://example.com", string(value))

	sealed, err := s.Seal("logs/a", []byte("x"))
	require.NoError(t, err)
	again, err := s.Seal("logs/a", []byte("x"))
	require.NoError(t, err)
	assert.NotEqual(t, sealed, again)
	_, err = s.Open("logs/b", sealed)
	require.ErrorContains(t, err, "another "+KeyVariable)
	_, err = s.Open("logs/a", nil)
	require.Error(t, err)

	var none *Sealer
	_, err = none.Seal("logs/a", nil)
	require.ErrorIs(t, err, ErrNoKey)
	_, err = none.Open("logs/a", sealed)
	require.ErrorIs(t, err, ErrNoKey)
	for _, bad := range []string{"", "x", "c2hvcnQ="} {
		_, err := New(bad)
		require.Error(t, err)
	}
}
