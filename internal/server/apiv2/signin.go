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
	"errors"
	"net/http"
	"strings"

	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
)

func (h *handler) GetSession(ctx context.Context, _ GetSessionRequestObject) (GetSessionResponseObject, error) {
	out := GetSession200JSONResponse{SignIn: SignIn{Providers: []IdentityProvider{}}}
	if h.SignIn != nil {
		out.SignIn.Enabled, out.SignIn.Recovery = true, h.SignIn.HasRecovery()
		for _, p := range h.SignIn.Providers() {
			provider := IdentityProvider{ID: p.ID, Name: p.Name, Scim: p.SCIM, Type: p.Type}
			if p.Problem != "" {
				provider.Problem = &p.Problem
			}
			out.SignIn.Providers = append(out.SignIn.Providers, provider)
		}
	}
	if auth.CallerOf(ctx).Authenticated {
		out.Caller = new(h.callerOf(ctx))
	}
	return out, nil
}

func signInProblem(err error) error {
	var wrong *signin.InvalidError
	if errors.As(err, &wrong) {
		return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
	}
	return knownProblem(err, []known{
		{signin.ErrProvider, http.StatusNotFound, auth.CodeNotFound},
		{signin.ErrReturn, http.StatusBadRequest, auth.CodeInvalidParameter},
		{signin.ErrNotFound, http.StatusNotFound, auth.CodeNotFound},
		{signin.ErrTooMany, http.StatusConflict, auth.CodeTooManyTokens},
		{signin.ErrNoRecovery, http.StatusNotFound, auth.CodeNotFound},
		{signin.ErrRecoveryKey, http.StatusForbidden, auth.CodeRecoveryKeyInvalid},
		{signin.ErrAttempts, http.StatusTooManyRequests, auth.CodeTooManyAttempts},
	})
}

// redirect sends a browser somewhere else, with cookies.
type redirect signin.Redirect

func (r redirect) visit(w http.ResponseWriter) error {
	for _, c := range r.Cookies {
		http.SetCookie(w, c)
	}
	w.Header().Set("Location", r.Location)
	// The address of the callback has the code.
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusFound)
	return nil
}

func (r redirect) VisitStartLoginResponse(w http.ResponseWriter) error      { return r.visit(w) }
func (r redirect) VisitFinishLoginResponse(w http.ResponseWriter) error     { return r.visit(w) }
func (r redirect) VisitFinishSAMLLoginResponse(w http.ResponseWriter) error { return r.visit(w) }

func (h *handler) StartLogin(ctx context.Context, r StartLoginRequestObject) (StartLoginResponseObject, error) {
	if h.SignIn == nil {
		return nil, signInProblem(signin.ErrProvider)
	}
	next, err := h.SignIn.Start(requestOf(ctx).WithContext(ctx), r.Provider, value(r.Params.Return, "/"))
	if err != nil {
		return nil, signInProblem(err)
	}
	return redirect(next), nil
}

func (h *handler) FinishLogin(ctx context.Context, r FinishLoginRequestObject) (FinishLoginResponseObject, error) {
	if h.SignIn == nil {
		return nil, signInProblem(signin.ErrProvider)
	}
	next, err := h.SignIn.Finish(requestOf(ctx).WithContext(ctx), r.Provider)
	if err != nil {
		return nil, signInProblem(err)
	}
	return redirect(next), nil
}

func (h *handler) FinishSAMLLogin(ctx context.Context, r FinishSAMLLoginRequestObject) (FinishSAMLLoginResponseObject, error) {
	if h.SignIn == nil {
		return nil, signInProblem(signin.ErrProvider)
	}
	next, err := h.SignIn.FinishSAML(requestOf(ctx).WithContext(ctx), r.Provider)
	if err != nil {
		return nil, signInProblem(err)
	}
	return redirect(next), nil
}

// samlMetadata is the metadata of Sartor for a SAML identity provider.
type samlMetadata []byte

func (m samlMetadata) VisitGetSAMLMetadataResponse(w http.ResponseWriter) error {
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(m)
	return err
}

func (h *handler) GetSAMLMetadata(ctx context.Context, r GetSAMLMetadataRequestObject) (GetSAMLMetadataResponseObject, error) {
	if h.SignIn == nil {
		return nil, signInProblem(signin.ErrProvider)
	}
	metadata, err := h.SignIn.SAMLMetadata(ctx, r.Provider)
	if err != nil {
		return nil, signInProblem(err)
	}
	return samlMetadata(metadata), nil
}

// loggedOut is the answer of Logout with a cookie.
type loggedOut struct {
	Logout200JSONResponse
	cookie *http.Cookie
}

func (r loggedOut) VisitLogoutResponse(w http.ResponseWriter) error {
	if r.cookie != nil {
		http.SetCookie(w, r.cookie)
	}
	return r.Logout200JSONResponse.VisitLogoutResponse(w)
}

func (h *handler) Logout(ctx context.Context, _ LogoutRequestObject) (LogoutResponseObject, error) {
	if h.SignIn == nil {
		return Logout200JSONResponse{}, nil
	}
	next, cookie, err := h.SignIn.Leave(ctx, auth.CallerOf(ctx).Identity)
	if err != nil {
		return nil, err
	}
	return loggedOut{Logout200JSONResponse{RedirectTo: optional(next)}, cookie}, nil
}

// recovered is the answer of Recover with the cookie.
type recovered struct{ cookie *http.Cookie }

func (r recovered) VisitRecoverResponse(w http.ResponseWriter) error {
	http.SetCookie(w, r.cookie)
	return Recover204Response{}.VisitRecoverResponse(w)
}

func (h *handler) Recover(ctx context.Context, r RecoverRequestObject) (RecoverResponseObject, error) {
	if h.SignIn == nil {
		return nil, signInProblem(signin.ErrNoRecovery)
	}
	cookie, err := h.SignIn.Recover(requestOf(ctx).WithContext(ctx), strings.TrimSpace(r.Body.Key))
	if err != nil {
		return nil, signInProblem(err)
	}
	return recovered{cookie}, nil
}

func tokenOf(t *signin.Token) PersonalToken {
	out := PersonalToken{ID: t.ID, Name: t.Name, Access: t.Access, CreatedAt: t.CreatedAt.UTC(), ExpiresAt: t.ExpiresAt.UTC()}
	if t.LastUsedAt != nil {
		out.LastUsedAt = utc(*t.LastUsedAt)
	}
	return out
}

func (h *handler) ListPersonalTokens(ctx context.Context, _ ListPersonalTokensRequestObject) (ListPersonalTokensResponseObject, error) {
	tokens, err := h.SignIn.Tokens(ctx, personWithSession(ctx).ID)
	if err != nil {
		return nil, err
	}
	out := ListPersonalTokens200JSONResponse{Items: []PersonalToken{}}
	for i := range tokens {
		out.Items = append(out.Items, tokenOf(&tokens[i]))
	}
	return out, nil
}

func (h *handler) CreatePersonalToken(ctx context.Context, r CreatePersonalTokenRequestObject) (CreatePersonalTokenResponseObject, error) {
	in := r.Body
	secret, t, err := h.SignIn.CreateToken(ctx, personWithSession(ctx).ID, in.Name,
		string(value(in.Access, PersonalTokenRead)), value(in.ExpiresInDays, signin.DefaultTokenDays))
	if err != nil {
		return nil, signInProblem(err)
	}
	return CreatePersonalToken201JSONResponse{Token: secret, PersonalToken: tokenOf(&t)}, nil
}

func (h *handler) RevokePersonalToken(ctx context.Context, r RevokePersonalTokenRequestObject) (RevokePersonalTokenResponseObject, error) {
	if err := h.SignIn.RevokeToken(ctx, personWithSession(ctx).ID, r.Token); err != nil {
		return nil, signInProblem(err)
	}
	return RevokePersonalToken204Response{}, nil
}

func (h *handler) ListUsers(ctx context.Context, r ListUsersRequestObject) (ListUsersResponseObject, error) {
	size, err := pageSize(r.Params.PageSize)
	if err != nil {
		return nil, err
	}
	search := value(r.Params.Search, "")
	query := queryHash("users", search)
	last, err := decodePageToken[signin.UserPosition](r.Params.PageToken, query)
	if err != nil {
		return nil, err
	}
	users, err := h.SignIn.Users(ctx, permitted(ctx), search, last, size+1)
	if err != nil {
		return nil, err
	}
	out := ListUsers200JSONResponse{Items: []User{}}
	if len(users) > size {
		users = users[:size]
		end := users[size-1]
		if out.NextPageToken, err = encodePageToken(query, signin.UserPosition{Name: end.Name, ID: end.ID}); err != nil {
			return nil, err
		}
	}
	for _, u := range users {
		item := User{
			ID: u.ID, Provider: u.Provider, Name: u.Name, UserName: optional(u.UserName), Email: optional(u.Email),
			Groups: u.Groups, GroupDetails: groupDetails(&u), Active: !u.Disabled, Scim: u.Provisioned,
			Sessions: u.Sessions, PersonalTokens: u.Tokens, CreatedAt: u.CreatedAt.UTC(),
		}
		if u.LastSignInAt != nil {
			item.LastSignInAt = utc(*u.LastSignInAt)
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

// groupDetails returns the groups of u with the names that are known.
func groupDetails(u *signin.User) GroupDetails {
	list := make(GroupDetails, 0, len(u.Groups))
	for _, id := range u.Groups {
		list = append(list, GroupDetail{ID: id, Name: optional(u.GroupNames[id])})
	}
	return list
}

func (h *handler) EndUserSessions(ctx context.Context, r EndUserSessionsRequestObject) (EndUserSessionsResponseObject, error) {
	if err := h.SignIn.EndUser(ctx, permitted(ctx), r.User); err != nil {
		return nil, signInProblem(err)
	}
	return EndUserSessions204Response{}, nil
}
