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

func (h *handler) GetSession(context.Context, GetSessionRequestObject) (GetSessionResponseObject, error) {
	return nil, notYet
}

func (h *handler) StartLogin(context.Context, StartLoginRequestObject) (StartLoginResponseObject, error) {
	return nil, notYet
}

func (h *handler) FinishLogin(context.Context, FinishLoginRequestObject) (FinishLoginResponseObject, error) {
	return nil, notYet
}

func (h *handler) Logout(context.Context, LogoutRequestObject) (LogoutResponseObject, error) {
	return nil, notYet
}

func (h *handler) Recover(context.Context, RecoverRequestObject) (RecoverResponseObject, error) {
	return nil, notYet
}

func (h *handler) ListPersonalTokens(context.Context, ListPersonalTokensRequestObject) (ListPersonalTokensResponseObject, error) {
	return nil, notYet
}

func (h *handler) CreatePersonalToken(context.Context, CreatePersonalTokenRequestObject) (CreatePersonalTokenResponseObject, error) {
	return nil, notYet
}

func (h *handler) RevokePersonalToken(context.Context, RevokePersonalTokenRequestObject) (RevokePersonalTokenResponseObject, error) {
	return nil, notYet
}

func (h *handler) ListUsers(context.Context, ListUsersRequestObject) (ListUsersResponseObject, error) {
	return nil, notYet
}

func (h *handler) EndUserSessions(context.Context, EndUserSessionsRequestObject) (EndUserSessionsResponseObject, error) {
	return nil, notYet
}
