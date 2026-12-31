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

var notYet = &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeInternal, Detail: "This server doesn't have this yet"}

func (h *handler) ListAPIKeys(context.Context, ListAPIKeysRequestObject) (ListAPIKeysResponseObject, error) {
	return nil, notYet
}

func (h *handler) ListAccessRules(context.Context, ListAccessRulesRequestObject) (ListAccessRulesResponseObject, error) {
	return nil, notYet
}

func (h *handler) GetAccessRule(context.Context, GetAccessRuleRequestObject) (GetAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) PutAccessRule(context.Context, PutAccessRuleRequestObject) (PutAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) DeleteAccessRule(context.Context, DeleteAccessRuleRequestObject) (DeleteAccessRuleResponseObject, error) {
	return nil, notYet
}

func (h *handler) ExportAuditEvents(context.Context, ExportAuditEventsRequestObject) (ExportAuditEventsResponseObject, error) {
	return nil, notYet
}
