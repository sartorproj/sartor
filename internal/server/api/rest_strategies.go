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
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ListStrategies lists all available recommendation strategies.
func (h *Handler) ListStrategies(w http.ResponseWriter, r *http.Request) {
	_, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Get strategy registry from calculator
	registry := h.calculator.GetRegistry()
	strategyNames := registry.List()

	strategies := make([]map[string]interface{}, 0, len(strategyNames))
	for _, name := range strategyNames {
		s, exists := registry.Get(name)
		if !exists {
			continue
		}
		spec := s.GetDefaultFitProfileSpec()
		strategies = append(strategies, map[string]interface{}{
			"name":        name,
			"displayName": spec.DisplayName,
			"description": spec.Description,
		})
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    strategies,
	})
}

// GetStrategy returns details for a specific strategy including its default spec.
func (h *Handler) GetStrategy(w http.ResponseWriter, r *http.Request) {
	_, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	// Extract strategy name from path: /api/v1/strategies/{name}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/strategies/")
	if path == "" {
		writeError(w, http.StatusBadRequest, "strategy name required")
		return
	}

	registry := h.calculator.GetRegistry()
	s, exists := registry.Get(path)
	if !exists {
		writeError(w, http.StatusNotFound, fmt.Sprintf("strategy %s not found", path))
		return
	}

	spec := s.GetDefaultFitProfileSpec()
	result := map[string]interface{}{
		"name":              spec.Strategy,
		"displayName":       spec.DisplayName,
		"description":       spec.Description,
		"parametersSchema":  spec.ParametersSchema,
		"exampleParameters": spec.ExampleParameters,
	}

	writeJSON(w, http.StatusOK, Response{
		Success: true,
		Data:    result,
	})
}
