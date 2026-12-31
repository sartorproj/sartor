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

// canApprove tells whether people can sign in to this server.
func (h *handler) canApprove() bool { return false }

func (h *handler) ApproveChange(context.Context, ApproveChangeRequestObject) (ApproveChangeResponseObject, error) {
	return nil, notYet
}

func (h *handler) RejectChange(context.Context, RejectChangeRequestObject) (RejectChangeResponseObject, error) {
	return nil, notYet
}
