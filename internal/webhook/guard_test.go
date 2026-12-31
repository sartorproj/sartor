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
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func networks(t *testing.T, list string) []netip.Prefix {
	t.Helper()
	parsed, err := ParseNetworks(list)
	require.NoError(t, err)
	return parsed
}

func TestNetworks_Permit(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
	private := Networks{Allowed: networks(t, "0.0.0.0/0, ::/0"), Denied: networks(t, "10.9.0.0/16")}
	for address, want := range map[string]struct{ byDefault, allowed bool }{
		"8.8.8.8":                {true, true},
		"2606:4700:4700::1111":   {true, true},
		"::ffff:8.8.8.8":         {true, true},
		"64:ff9b::808:808":       {true, true},
		"127.0.0.1":              {false, true},
		"::1":                    {false, true},
		"::ffff:127.0.0.1":       {false, true},
		"10.1.2.3":               {false, true},
		"10.9.2.3":               {false, false},
		"10.96.0.1":              {false, false},
		"::ffff:10.96.0.1":       {false, false},
		"64:ff9b::a60:1":         {false, false},
		"172.31.0.1":             {false, true},
		"192.168.1.1":            {false, true},
		"100.64.0.1":             {false, true},
		"100.100.100.200":        {false, false},
		"168.63.129.16":          {false, false},
		"169.254.169.254":        {false, false},
		"169.254.170.2":          {false, false},
		"::ffff:169.254.169.254": {false, false},
		"64:ff9b::a9fe:a9fe":     {false, false},
		"192.0.0.192":            {false, false},
		"fe80::1%eth0":           {false, false},
		"fd00:ec2::254":          {false, false},
		"fd20:ce::254":           {false, false},
		"fd00::1":                {false, true},
		"0.0.0.0":                {false, false},
		"::":                     {false, false},
		"224.0.0.1":              {false, true},
		"255.255.255.255":        {false, true},
		"2002:7f00:1::":          {false, true},
	} {
		assert.Equal(t, want.byDefault, Networks{}.permit(netip.MustParseAddr(address), schemeHTTPS), address)
		assert.Equal(t, want.allowed, private.permit(netip.MustParseAddr(address), schemeHTTPS), address)
		assert.False(t, Networks{}.permit(netip.MustParseAddr(address), schemeHTTP), address)
	}
	assert.False(t, Networks{}.permit(netip.Addr{}, schemeHTTPS))
}

func TestParseNetworks(t *testing.T) {
	assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16"), netip.MustParsePrefix("192.0.2.7/32")},
		networks(t, "10.1.2.3/16, 192.0.2.7,"))
	for _, bad := range []string{"example.com", "10.0.0.0/33", "fe80::1%eth0", "::ffff:10.0.0.0/104"} {
		_, err := ParseNetworks(bad)
		require.Error(t, err, bad)
	}
}

func TestParseURL(t *testing.T) {
	loopback := Networks{Allowed: networks(t, "127.0.0.0/8")}
	for raw, want := range map[string]struct {
		networks Networks
		problem  string
	}{
		"https://hooks.example.com/a?b=hunter2":                    {},
		"https://8.8.8.8":                                          {},
		"http://hooks.example.com/hunter2":                         {Networks{}, "https://"},
		"http://receiver:8080/":                                    {loopback, ""},
		"http://127.0.0.1/hunter2":                                 {loopback, ""},
		"https://127.0.0.1/hunter2":                                {Networks{}, "can't be sent to this address"},
		"https://[::1]/hunter2":                                    {Networks{}, "can't be sent to this address"},
		"https://[fe80::1%25eth0]/hunter2":                         {loopback, "can't be sent to this address"},
		"https://169.254.169.254/hunter2":                          {loopback, "can't be sent to this address"},
		"http://8.8.8.8/hunter2":                                   {loopback, "can't be sent to this address"},
		"https://user:hunter2@example.com":                         {Networks{}, "user, a password"},
		"https://example.com/#hunter2":                             {Networks{}, "fragment"},
		"ftp://example.com/hunter2":                                {Networks{}, "https://"},
		"hunter2":                                                  {Networks{}, "can't be read"},
		"https:hunter2":                                            {Networks{}, "can't be read"},
		"https:///hunter2":                                         {Networks{}, "can't be read"},
		"https://exa mple.com/hunter2":                             {Networks{}, "can't be read"},
		"https://example.com/" + strings.Repeat("hunter2", maxURL): {Networks{}, "longer than"},
	} {
		_, err := want.networks.parseURL(raw)
		if want.problem == "" {
			require.NoError(t, err, raw)
			continue
		}
		require.ErrorContains(t, err, want.problem, raw)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}

func TestClient_ChecksTheNameEveryTime(t *testing.T) {
	seen := map[string]int{}
	start := func(address string) (string, *http.Server, error) {
		listener, err := net.Listen("tcp", address)
		if err != nil {
			return "", nil, err
		}
		server := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			seen[r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()]++
		})} //nolint:gosec // a test
		go func() { _ = server.Serve(listener) }()
		t.Cleanup(func() { _ = server.Close() })
		return listener.Addr().String(), server, nil
	}
	// Both servers need the same port at two addresses. Another test binary can
	// take that port in between, so try again with a fresh port when that happens.
	var public, internal, port string
	for range 50 {
		var server *http.Server
		var err error
		public, server, err = start("127.0.0.2:0")
		require.NoError(t, err)
		_, port, _ = net.SplitHostPort(public)
		if internal, _, err = start("127.0.0.1:" + port); err == nil {
			break
		}
		_ = server.Close()
		internal = ""
	}
	require.NotEmpty(t, internal, "the port was taken every time")

	answers := []string{"127.0.0.2", "127.0.0.1", "169.254.169.254"}
	resolver := fakeDNS(t, func() string {
		if len(answers) > 1 {
			defer func() { answers = answers[1:] }()
		}
		return answers[0]
	})
	client := Networks{Allowed: networks(t, "127.0.0.2")}.client(schemeHTTP, resolver)
	send := func() error {
		answer, err := client.Get("http://rebind.example.com:" + port)
		if err == nil {
			_ = answer.Body.Close()
		}
		return err
	}
	require.NoError(t, send())
	require.ErrorIs(t, send(), errRefusedAddress)
	require.ErrorIs(t, send(), errRefusedAddress)
	assert.Equal(t, map[string]int{public: 1}, seen, internal)
}

func TestDescribe(t *testing.T) {
	for want, err := range map[string]error{
		"The address isn't allowed":               &net.OpError{Err: errRefusedAddress},
		"There was no answer within 10s":          context.DeadlineExceeded,
		"The name of the host can't be looked up": &net.DNSError{Name: "secret"},
		"The certificate isn't valid":             &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}},
		"There is no encrypted connection":        tls.RecordHeaderError{Msg: "secret"},
		"The connection was refused":              &net.OpError{Err: syscall.ECONNREFUSED},
		"The connection failed":                   errors.New("secret"),
	} {
		assert.Equal(t, want, describe(fmt.Errorf("secret: %w", err)))
	}
}
