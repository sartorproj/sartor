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

package apiv2

import (
	"context"
	"net/http"

	"github.com/sartorproj/sartor/internal/server/auth"
)

var errPlanned = &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeNotFound, Detail: "This server can't do this yet"}

func (h *handler) CreateBootstrapToken(context.Context, CreateBootstrapTokenRequestObject) (CreateBootstrapTokenResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) CreateCluster(context.Context, CreateClusterRequestObject) (CreateClusterResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) GetChange(context.Context, GetChangeRequestObject) (GetChangeResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) GetEffectiveSettings(context.Context, GetEffectiveSettingsRequestObject) (GetEffectiveSettingsResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) GetOverride(context.Context, GetOverrideRequestObject) (GetOverrideResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) PutOverride(context.Context, PutOverrideRequestObject) (PutOverrideResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) DeleteOverride(context.Context, DeleteOverrideRequestObject) (DeleteOverrideResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) ListOverrides(context.Context, ListOverridesRequestObject) (ListOverridesResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) ListPolicies(context.Context, ListPoliciesRequestObject) (ListPoliciesResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) GetPolicy(context.Context, GetPolicyRequestObject) (GetPolicyResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) PutPolicy(context.Context, PutPolicyRequestObject) (PutPolicyResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) DeletePolicy(context.Context, DeletePolicyRequestObject) (DeletePolicyResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) PreviewPolicy(context.Context, PreviewPolicyRequestObject) (PreviewPolicyResponseObject, error) {
	return nil, errPlanned
}

func (h *handler) ListPolicyPresets(context.Context, ListPolicyPresetsRequestObject) (ListPolicyPresetsResponseObject, error) {
	return nil, errPlanned
}
