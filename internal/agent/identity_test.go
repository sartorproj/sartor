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

package agent

import (
	"context"
	"crypto/x509"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/pki"
)

func TestParseServers(t *testing.T) {
	list, err := ParseServers(" grpcs://a.example.com:8443, ,wss://b.example.com,wss://c.example.com/x/connect ")
	require.NoError(t, err)
	got := make([]string, 0, len(list))
	for _, u := range list {
		got = append(got, u.String())
	}
	assert.Equal(t, "grpcs://a.example.com:8443", got[0])
	assert.Regexp(t, `^wss://b\.example\.com/.+`, got[1])
	assert.Equal(t, "wss://c.example.com/x/connect", got[2])

	for in, want := range map[string]string{
		"": "no address", " , ": "no address",
		"a.example.com:8443":                "must",
		"grpcs://a.example.com":             "must have a port",
		"grpcs://a.example.com:1/x":         "no path",
		"http://a.example.com:1":            "must begin with",
		"wss://a.example.com?x=1":           "must look like",
		"wss://user:hunter2@a.example.com":  "must not have a user or password",
		"wss://user:hunter2@a.example.com:": "must not have a user or password",
		"wss://hunter2:bad port":            "can't be read",
	} {
		_, err := ParseServers(in)
		require.ErrorContains(t, err, want, in)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}

func TestRenewalDue(t *testing.T) {
	authority, _ := newAuthority(t)
	other, _ := newAuthority(t)
	key, err := pki.NewKey()
	require.NoError(t, err)
	request, err := pki.NewRequest(key)
	require.NoError(t, err)
	c, err := authority.SignAgent(request, "shop")
	require.NoError(t, err)
	signer := func(a *pki.Authority) *x509.Certificate {
		list, err := pki.ParseCertificates(a.Trusted())
		require.NoError(t, err)
		return list[0]
	}
	third := c.NotAfter.Sub(c.NotBefore) / 3
	assert.False(t, renewalDue(c, signer(authority), c.NotBefore.Add(third-time.Minute)))
	assert.True(t, renewalDue(c, signer(authority), c.NotBefore.Add(third+time.Minute)))
	assert.True(t, renewalDue(c, signer(other), c.NotBefore), "another authority signs now")
}

// A Secret that somebody changed is as good as none.
func TestAgent_DamagedIdentity(t *testing.T) {
	s := newServer(t)
	authority, _ := newAuthority(t)
	r := s.start(authority, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	c.putToken(s.token("shop", false))
	p := c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	p.stop()

	key, err := pki.NewKey()
	require.NoError(t, err)
	other, err := pki.EncodeKey(key)
	require.NoError(t, err)
	for damaged, want := range map[string]string{
		"damaged": "tls.key in the Secret sartor/identity", string(other): "is not that of the certificate",
	} {
		secret, again := c.secret(), s.reconnected("shop")
		secret.Data["tls.key"] = []byte(damaged)
		require.NoError(t, c.client.Update(context.Background(), secret))
		c.putToken(s.token("shop", false))
		p = c.run(c.options(r, r.grpc), testTiming)
		eventually(t, again, "registered again")
		p.stop()
		assert.Contains(t, c.logs.String(), want)
		assert.NotEqual(t, damaged, string(c.secret().Data["tls.key"]))
	}
}
