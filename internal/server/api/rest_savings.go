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
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/service"
)

const (
	defaultTopGainsLimit = 20
	maxTopGainsLimit     = 200
)

// listTailoringsForAnalytics lists all Tailorings, writing the error response
// when the list fails.
func (h *Handler) listTailoringsForAnalytics(w http.ResponseWriter, r *http.Request) ([]autoscalingv1alpha1.Tailoring, bool) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	items, err := h.service.Tailorings(ctx, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return items, true
}

// GetSavings returns the request change recommended by the last analysis of
// every Tailoring, multiplied by the workload's replica count, in total, per
// cluster and per workload namespace. The optional query parameters
// pricingProvider and pricingRegion, or cpuPricePerCoreHour and
// memPricePerGiBHour, add cost figures; spec.pricing of the Atelier is the
// default.
func (h *Handler) GetSavings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	prices, err := parsePricing(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	report, err := h.service.Savings(r.Context(), prices)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: report})
}

// GetTopGains returns the containers with the largest reclaimable CPU and
// memory requests (multiplied by replicas). The optional limit query
// parameter (1 to 200, default 20) bounds each list.
func (h *Handler) GetTopGains(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	limit, err := parseTopGainsLimit(r.URL.Query())
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, ok := h.listTailoringsForAnalytics(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: service.BuildTopGains(items, limit)})
}

// GetWorkloadSavings returns one savings row per Tailoring, computed like
// GetSavings, with filters, sorting and pagination; see the API reference.
func (h *Handler) GetWorkloadSavings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query string: "+err.Error())
		return
	}
	prices, err := parsePricing(query)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	h.service.AddDefaultPrices(r.Context(), &prices)
	q, err := parseWorkloadQuery(query, prices)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, ok := h.listTailoringsForAnalytics(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, Response{Success: true, Data: service.BuildWorkloadSavings(items, q)})
}

// GetVerifiedSavings returns what the merged pull requests saved without
// taking cpu or memory the workloads need. It takes the price parameters and
// uses the default prices of GetSavings.
func (h *Handler) GetVerifiedSavings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "malformed query string: "+err.Error())
		return
	}
	prices, err := parsePricing(query)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items, ok := h.listTailoringsForAnalytics(w, r)
	if !ok {
		return
	}
	h.service.AddDefaultPrices(r.Context(), &prices)
	writeJSON(w, http.StatusOK, Response{Success: true, Data: service.BuildVerifiedSavings(items, prices)})
}

// parsePricing reads the optional price parameters. cpuPricePerCoreHour and
// memPricePerGiBHour each win over the built-in price of pricingProvider and
// pricingRegion.
func parsePricing(query url.Values) (service.SavingsPricing, error) {
	var out service.SavingsPricing
	var err error
	if out.CPUPricePerCoreHour, err = parsePrice(query, "cpuPricePerCoreHour"); err != nil {
		return service.SavingsPricing{}, err
	}
	if out.MemPricePerGiBHour, err = parsePrice(query, "memPricePerGiBHour"); err != nil {
		return service.SavingsPricing{}, err
	}
	builtin, err := parseBuiltinPrice(query)
	if err != nil {
		return service.SavingsPricing{}, err
	}
	if out.Priced() {
		out.Source = pricing.SourceOverride
	}
	if builtin != nil {
		out.Fill(*builtin)
	}
	return out, nil
}

// parseBuiltinPrice looks up the built-in price of pricingProvider in
// pricingRegion, or in the provider's default region without one. It returns
// nil without a pricingProvider.
func parseBuiltinPrice(query url.Values) (*pricing.UnitPrice, error) {
	provider, hasProvider, err := singleParam(query, "pricingProvider")
	if err != nil {
		return nil, err
	}
	region, hasRegion, err := singleParam(query, "pricingRegion")
	if err != nil {
		return nil, err
	}
	switch {
	case !hasProvider && !hasRegion:
		return nil, nil
	case !hasProvider:
		return nil, errors.New("pricingRegion needs pricingProvider")
	case hasRegion && strings.TrimSpace(region) == "":
		return nil, errors.New("invalid pricingRegion: must not be empty; leave it out to use the default region")
	}
	price, err := pricing.Lookup(provider, region)
	if err != nil {
		return nil, err
	}
	return &price, nil
}

// parsePrice reads an optional price parameter from 0 to pricing.MaxPrice.
func parsePrice(query url.Values, name string) (*float64, error) {
	if !query.Has(name) {
		return nil, nil
	}
	raw := query.Get(name)
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || v < 0 || v > pricing.MaxPrice {
		return nil, fmt.Errorf("invalid %s %q: must be a non-negative number up to %g", name, raw, pricing.MaxPrice)
	}
	return &v, nil
}

// parseTopGainsLimit reads the limit parameter: an integer from 1 to
// maxTopGainsLimit, defaultTopGainsLimit when absent.
func parseTopGainsLimit(query url.Values) (int, error) {
	if !query.Has("limit") {
		return defaultTopGainsLimit, nil
	}
	raw := query.Get("limit")
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > maxTopGainsLimit {
		return 0, fmt.Errorf("invalid limit %q: must be an integer from 1 to %d", raw, maxTopGainsLimit)
	}
	return n, nil
}

const (
	defaultWorkloadsLimit = 50
	maxWorkloadsLimit     = 500
	maxSearchLength       = 253
	defaultWorkloadsSort  = "cluster"
)

var kindPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,62}$`)

// parseWorkloadQuery reads the parameters of GetWorkloadSavings other than
// the prices, which decide the valid sort keys. Unknown parameters are ignored.
func parseWorkloadQuery(query url.Values, prices service.SavingsPricing) (service.WorkloadQuery, error) {
	q := service.WorkloadQuery{Pricing: prices}
	if err := parseWorkloadFilters(query, &q); err != nil {
		return service.WorkloadQuery{}, err
	}
	if err := parseWorkloadPage(query, &q); err != nil {
		return service.WorkloadQuery{}, err
	}
	return q, nil
}

// parseWorkloadFilters reads the filter parameters into q.
func parseWorkloadFilters(query url.Values, q *service.WorkloadQuery) error {
	var err error
	q.Clusters, _ = setParam(query, "cluster", func(v string) (string, bool) { return v, true }, "")
	if q.Namespaces, err = setParam(query, "namespace", func(v string) (string, bool) {
		return v, len(validation.IsDNS1123Label(v)) == 0
	}, "a Kubernetes namespace name"); err != nil {
		return err
	}
	if q.Kinds, err = setParam(query, "kind", func(v string) (string, bool) {
		return strings.ToLower(v), kindPattern.MatchString(v)
	}, "a Kubernetes kind such as Deployment, StatefulSet or DaemonSet"); err != nil {
		return err
	}
	if q.Directions, err = enumParam(query, "direction", service.Directions); err != nil {
		return err
	}
	if q.Autoscalers, err = enumParam(query, "autoscalerKind", service.AutoscalerFilters); err != nil {
		return err
	}
	if q.Conflicts, err = boolParam(query, "conflicts"); err != nil {
		return err
	}
	if q.Included, err = boolParam(query, "included"); err != nil {
		return err
	}
	search, _, err := singleParam(query, "search")
	if err != nil {
		return err
	}
	if len(search) > maxSearchLength {
		return fmt.Errorf("invalid search: must be at most %d characters", maxSearchLength)
	}
	q.Search = strings.ToLower(strings.TrimSpace(search))
	return nil
}

// parseWorkloadPage reads the sort, order and pagination parameters into q.
func parseWorkloadPage(query url.Values, q *service.WorkloadQuery) error {
	sortName, ok, err := singleParam(query, "sort")
	if err != nil {
		return err
	}
	if !ok {
		sortName = defaultWorkloadsSort
	}
	if q.Sort, ok = service.LookupWorkloadSortKey(sortName); !ok {
		names := make([]string, 0, len(service.WorkloadSortKeys))
		for _, k := range service.WorkloadSortKeys {
			names = append(names, k.Name)
		}
		return fmt.Errorf("invalid sort %q: must be one of %s", sortName, strings.Join(names, ", "))
	}
	if q.Sort.NeedsPrice && !q.Pricing.Priced() {
		return fmt.Errorf("sort %s needs cpuPricePerCoreHour or memPricePerGiBHour, or pricingProvider, or spec.pricing in the Atelier", q.Sort.Name)
	}
	order, ok, err := singleParam(query, "order")
	if err != nil {
		return err
	}
	switch {
	case !ok, strings.EqualFold(order, "asc"):
	case strings.EqualFold(order, "desc"):
		q.Desc = true
	default:
		return fmt.Errorf("invalid order %q: must be asc or desc", order)
	}
	if q.Limit, err = intParam(query, "limit", 1, maxWorkloadsLimit, defaultWorkloadsLimit); err != nil {
		return err
	}
	q.Offset, err = intParam(query, "offset", 0, math.MaxInt32, 0)
	return err
}
