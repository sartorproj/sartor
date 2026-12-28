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
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/common/model"
)

// getOnlyRoundTripper answers POST requests itself with 405 Method Not
// Allowed. The Prometheus client library sends every query as POST and
// repeats it as GET after a 405, so only the GET leaves the process.
type getOnlyRoundTripper struct {
	rt http.RoundTripper
}

func (g getOnlyRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost {
		return g.rt.RoundTrip(req)
	}
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return &http.Response{
		Status:     "405 Method Not Allowed",
		StatusCode: http.StatusMethodNotAllowed,
		Proto:      "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:  http.Header{},
		Body:    http.NoBody,
		Request: req,
	}, nil
}

// HasContainerMetrics reports whether the backend has current cAdvisor memory
// series, which every recommendation needs. It fails when the backend cannot
// be queried.
func (c *Client) HasContainerMetrics(ctx context.Context) (bool, error) {
	result, _, _, err := c.api.Query(ctx, `count(container_memory_working_set_bytes{container!=""})`, time.Now())
	if err != nil {
		return false, err
	}
	vector, ok := result.(model.Vector)
	if !ok {
		return false, fmt.Errorf("unexpected %s response", result.Type())
	}
	return len(vector) > 0 && vector[0].Value > 0, nil
}
