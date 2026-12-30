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
package main

import (
	"encoding/base64"
	"flag"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhookFlags(t *testing.T) {
	options := func(key string, args ...string) error {
		var f webhookFlags
		fs := flag.NewFlagSet("server", flag.ContinueOnError)
		f.bind(fs)
		require.NoError(t, fs.Parse(args))
		networks, sealer, err := f.options(key)
		if err == nil && key == "" {
			assert.Nil(t, sealer)
		}
		if len(args) > 1 && err == nil {
			prefix := netip.MustParsePrefix
			assert.Equal(t, []netip.Prefix{prefix("10.0.0.0/8"), prefix("fd00::/8")}, networks.Allowed)
			assert.Equal(t, []netip.Prefix{prefix("10.1.0.0/16")}, networks.Denied)
		}
		return err
	}
	err := options("")
	require.NoError(t, err)
	err = options(base64.StdEncoding.EncodeToString(make([]byte, 32)),
		"--webhook-allowed-networks=10.0.0.0/8, fd00::/8", "--webhook-denied-networks=10.1.0.0/16")
	require.NoError(t, err)
	err = options("hunter2")
	require.ErrorContains(t, err, "SARTOR_ENCRYPTION_KEY")
	assert.NotContains(t, err.Error(), "hunter2")
	for _, name := range []string{"allowed", "denied"} {
		err = options("", "--webhook-"+name+"-networks=10.0.0.1/8x")
		require.ErrorContains(t, err, name)
	}
}
