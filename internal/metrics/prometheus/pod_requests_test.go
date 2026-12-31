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

package prometheus

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/metrics"
)

func TestGetPodRequests(t *testing.T) {
	request := func(source, agg, container, res, value string) sample {
		return sample{labels: map[string]string{sourceLabel: source, aggLabel: agg, "container": container, "resource": res}, value: value}
	}
	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.FormValue("query")
		writeVector(w,
			sample{labels: map[string]string{sourceLabel: srcPods}, value: "3"},
			request(srcRequests, "min", "app", "cpu", "0.25"),
			request(srcRequests, "max", "app", "cpu", "0.5"),
			request(srcRequests, "count", "app", "cpu", "2"),
			request(srcRequests, "min", "app", "memory", "134217728"),
			request(srcRequests, "max", "app", "memory", "134217728"),
			request(srcRequests, "count", "app", "memory", "3"),
			request(srcSidecars, "min", "proxy", "cpu", "0.1"),
			request(srcSidecars, "max", "proxy", "cpu", "0.1"),
			request(srcSidecars, "count", "proxy", "cpu", "3"),
			request(srcRequests, "min", "app", "cpu", "NaN"), // ignored
			request(srcRequests, "min", "", "cpu", "7"),      // no container: ignored
		)
	}))
	defer server.Close()
	c, err := NewClient(Config{URL: server.URL, OwnerJoinOnly: true})
	require.NoError(t, err)

	got, err := c.GetPodRequests(context.Background(), "apps", Workload{Kind: KindDeployment, Name: "web"})
	require.NoError(t, err)
	_, err = metricsql.Parse(query)
	require.NoError(t, err, query)
	assert.Equal(t, 3, got.Pods)
	assert.True(t, got.Sidecars)
	require.Len(t, got.CPU, 2)
	same := func(v string, r resource.Quantity) {
		assert.Zero(t, r.Cmp(resource.MustParse(v)), "%s is not %s", r.String(), v)
	}
	same("250m", got.CPU["app"].Min)
	same("500m", got.CPU["app"].Max)
	assert.Equal(t, 2, got.CPU["app"].Pods)
	same("100m", got.CPU["proxy"].Min)
	require.Len(t, got.Memory, 1)
	same("128Mi", got.Memory["app"].Min)

	server.Close()
	_, err = c.GetPodRequests(context.Background(), "apps", metrics.Workload{Kind: KindDeployment, Name: "web"})
	assert.Error(t, err)
}
