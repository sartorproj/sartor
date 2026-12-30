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
	"flag"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/service"
)

func TestDiscoverFlags(t *testing.T) {
	parse := func(args ...string) (*service.DiscoveryOptions, error) {
		var f discoverFlags
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		f.bind(fs)
		require.NoError(t, fs.Parse(args))
		return f.options()
	}

	opts, err := parse()
	require.NoError(t, err)
	assert.Nil(t, opts, "off by default")

	opts, err = parse("--auto-discover")
	require.NoError(t, err)
	assert.Equal(t, &service.DiscoveryOptions{Interval: 6 * time.Hour}, opts)

	opts, err = parse("--auto-discover", "--auto-discover-interval=1h",
		"--auto-discover-namespaces=apps, other,", "--auto-discover-cluster=east", "--auto-discover-read-nodes")
	require.NoError(t, err)
	assert.Equal(t, &service.DiscoveryOptions{
		Interval: time.Hour, Namespaces: []string{"apps", "other"}, Cluster: "east", ReadNodes: true,
	}, opts)

	_, err = parse("--auto-discover", "--auto-discover-interval=1m")
	assert.ErrorContains(t, err, "at least 5m0s")
	_, err = parse("--auto-discover", "--auto-discover-namespaces=apps/*")
	assert.ErrorContains(t, err, "not a namespace name")
}
