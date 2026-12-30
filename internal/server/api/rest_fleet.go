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

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/sartorproj/sartor/internal/service"
)

// fleetAnswerTimeout is when GetFleet answers with the parts that are
// ready. It leaves room below the API server's write timeout of 15s.
const fleetAnswerTimeout = 12 * time.Second

// GetFleet returns the total requests, limits and average usage over time of
// the workloads with a Tailoring (scope=managed) or of every pod (scope=all).
// The window is read in parts of one UTC day, which are cached; what is not
// ready within fleetAnswerTimeout is left out and finishes in the background.
func (h *Handler) GetFleet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query string: "+err.Error())
		return
	}
	q, err := parseFleetQuery(values)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), fleetAnswerTimeout)
	defer cancel()
	report, err := h.service.Fleet(ctx, q)
	if err != nil {
		status := statusOf(err)
		var nf *service.NotFoundError
		if errors.As(err, &nf) {
			status = http.StatusNotFound
		}
		writeError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: report})
}

func parseFleetQuery(query url.Values) (service.FleetQuery, error) {
	q := service.FleetQuery{Scope: service.FleetScopeManaged, Window: service.FleetWindows[0]}
	if raw, ok, err := singleParam(query, "scope"); err != nil {
		return q, err
	} else if ok && raw != "" {
		if raw != service.FleetScopeManaged && raw != service.FleetScopeAll {
			return q, fmt.Errorf("invalid scope %q: must be managed or all", raw)
		}
		q.Scope = raw
	}
	if raw, ok, err := singleParam(query, "window"); err != nil {
		return q, err
	} else if ok && raw != "" {
		i := slices.IndexFunc(service.FleetWindows, func(w service.FleetWindow) bool { return service.Hours(w.Length) == raw })
		if i < 0 {
			return q, fmt.Errorf("invalid window %q: must be 168h, 336h or 720h", raw)
		}
		q.Window = service.FleetWindows[i]
	}
	var err error
	if q.Clusters, err = setParam(query, "cluster", func(v string) (string, bool) { return v, true }, ""); err != nil {
		return q, err
	}
	q.Namespaces, err = setParam(query, "namespace", func(v string) (string, bool) {
		return v, len(validation.IsDNS1123Label(v)) == 0
	}, "a Kubernetes namespace name")
	return q, err
}
