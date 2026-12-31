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

package signin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/elimity-com/scim"
	scimerrors "github.com/elimity-com/scim/errors"
	"github.com/elimity-com/scim/optional"
	"github.com/elimity-com/scim/schema"
	"github.com/scim2/filter-parser/v2"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
)

// PathSCIM is where identity providers send people and groups, with the id of the provider behind it.
const PathSCIM = "/scim/v2/"

const (
	// maxSCIMBody is for everything but groups. maxGroupBody is enough for one with maxMembers and the
	// name of each, and only one body that is larger than maxSCIMBody is read at a time.
	maxSCIMBody, maxGroupBody = 1 << 20, 8 << 20
	// maxBodyWait is how long another one waits. It is less than the server has for an answer.
	maxBodyWait = 5 * time.Second
	// maxSCIMQuery and maxSCIMPath are longer than any filter that a provider needs, and keep the parser
	// from deep ones.
	maxSCIMQuery, maxSCIMPath = 4096, 1024
	maxSCIMPage               = 200
	maxOperations             = 1000
	// contactPeriod is how exact the time of the last request is.
	contactPeriod = time.Minute
)

// The names of attributes. Those that come from a path or a filter are in lower case.
const (
	attrActive      = "active"
	attrDisplayName = "displayname"
	attrExternalID  = "externalid"
	attrName        = "name"
	attrEmails      = "emails"
	attrMembers     = "members"
	attrType        = "type"
	attrUserName    = "userName"
	attrValue       = "value"
)

// SCIM serves PathSCIM. Only the tokens for it in the settings count there, and they count nowhere else.
func (s *Service) SCIM() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, PathSCIM), "/")
		p := s.scimProvider(id, r.Header.Values("Authorization"))
		if p == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="sartor-scim"`)
			writeSCIM(w, scimerrors.ScimError{Status: http.StatusUnauthorized, Detail: "This needs the SCIM token of the identity provider in the address"})
			return
		}
		ctx := actor.Into(r.Context(), actor.Actor{Kind: actor.System, Name: "SCIM " + p.Name, Origin: actor.OriginSCIM})
		if refused := s.contact(ctx, p); refused != nil {
			writeSCIM(w, *refused)
			return
		}
		kind, _, _ := strings.Cut(path, "/")
		body, done, refused := s.scimBody(w, r, kind)
		defer done()
		if refused != nil {
			writeSCIM(w, *refused)
			return
		}
		r = r.Clone(ctx)
		r.Body, r.URL.Path, r.URL.RawPath = io.NopCloser(bytes.NewReader(body)), "/"+path, ""
		s.scimServer(p).ServeHTTP(w, r)
	})
}

// scimProvider returns the identity provider with this id if one of its tokens is in header, or nil.
func (s *Service) scimProvider(id string, header []string) *provider {
	if len(header) != 1 {
		return nil
	}
	scheme, token, _ := strings.Cut(header[0], " ")
	sent := sha256.Sum256([]byte(strings.TrimSpace(token)))
	p := s.current.Load().providers[id]
	if p == nil || !p.SCIM.Enabled || !strings.EqualFold(scheme, "Bearer") {
		return nil
	}
	matches := 0
	for _, own := range p.scimTokens {
		want := sha256.Sum256([]byte(own))
		matches |= subtle.ConstantTimeCompare(sent[:], want[:])
	}
	if matches == 0 {
		return nil
	}
	return p
}

func writeSCIM(w http.ResponseWriter, e scimerrors.ScimError) {
	w.Header().Set("Content-Type", "application/scim+json")
	w.WriteHeader(e.Status)
	_ = json.NewEncoder(w).Encode(e)
}

// contact remembers that p has sent something.
func (s *Service) contact(ctx context.Context, p *provider) *scimerrors.ScimError {
	_, err := s.db.Exec(ctx, `INSERT INTO scim_providers (provider) VALUES ($1) ON CONFLICT (provider) DO UPDATE SET last_request_at = now()
		WHERE scim_providers.last_request_at < now() - $2::interval`, p.ID, contactPeriod)
	if err == nil {
		return nil
	}
	return new(s.scimFailed(ctx, p, err))
}

// scimFailed returns what p gets to know about err, which is nothing unless it is about the request.
// It sends the same again after a 500.
func (s *Service) scimFailed(ctx context.Context, p *provider, err error) scimerrors.ScimError {
	var known scimerrors.ScimError
	if errors.As(err, &known) {
		return known
	}
	s.log.Error(err, "Could not do what an identity provider sent over SCIM", "provider", p.ID, "requestId", audit.RequestOf(ctx).ID)
	return scimerrors.ScimError{Status: http.StatusInternalServerError, Detail: "The server can't do this at the moment. Try again later"}
}

// scimBody reads the body of a request for this kind of resource. done has to be called when nothing
// needs the body any more.
func (s *Service) scimBody(w http.ResponseWriter, r *http.Request, kind string) (body []byte, done func(), refused *scimerrors.ScimError) {
	done = func() {}
	if len(r.URL.RawQuery) > maxSCIMQuery {
		return nil, done, new(tooLong("The query"))
	}
	limit := int64(maxSCIMBody)
	if kind == kindGroups {
		limit = maxGroupBody
	}
	from := http.MaxBytesReader(w, r.Body, limit)
	body, err := io.ReadAll(io.LimitReader(from, maxSCIMBody))
	if err == nil && len(body) == maxSCIMBody {
		select {
		case s.largeBody <- struct{}{}:
			done = func() { <-s.largeBody }
		case <-r.Context().Done():
			return nil, done, &scimBusy
		case <-time.After(maxBodyWait):
			return nil, done, &scimBusy
		}
		var rest []byte
		rest, err = io.ReadAll(from)
		body = append(body, rest...)
	}
	if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
		return nil, done, &scimerrors.ScimError{Status: http.StatusRequestEntityTooLarge, Detail: "The body is larger than " + strconv.FormatInt(limit, 10) + " bytes"}
	}
	if err != nil {
		return nil, done, &scimerrors.ScimErrorInvalidSyntax
	}
	body, refused = tidied(body, kind)
	return body, done, refused
}

var scimBusy = scimerrors.ScimError{Status: http.StatusServiceUnavailable, Detail: "The server is busy with another large group. Try again later"}

// tidied leaves out what Sartor doesn't use, and makes booleans of texts such as "False", which some
// providers send.
func tidied(body []byte, kind string) ([]byte, *scimerrors.ScimError) {
	if len(body) == 0 {
		return body, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var content map[string]any
	err := decoder.Decode(&content)
	if err != nil {
		return nil, &scimerrors.ScimErrorInvalidSyntax
	}
	withBooleans(content)
	for name, value := range content {
		operations, ok := value.([]any)
		if !strings.EqualFold(name, "Operations") {
			if !strings.EqualFold(name, "schemas") && !slices.Contains(usedAttributes[kind], strings.ToLower(name)) {
				if misplaced(name, value, kind) {
					return nil, new(scimerrors.ScimErrorBadRequest("active has to be an attribute of the user itself, not of another one"))
				}
				delete(content, name)
			}
			continue
		}
		if !ok {
			continue
		}
		if len(operations) > maxOperations {
			return nil, new(tooLong("The list of operations"))
		}
		for _, o := range operations {
			operation, _ := o.(map[string]any)
			if refused := checkOperation(operation); refused != nil {
				return nil, refused
			}
		}
		used := slices.DeleteFunc(slices.Clone(operations), func(o any) bool {
			operation, ok := o.(map[string]any)
			return ok && !leaveUsed(operation, kind)
		})
		if len(used) == 0 && len(operations) > 0 {
			used = []any{map[string]any{"op": "add", attrValue: map[string]any{}}} // There has to be one.
		}
		content[name] = used
	}
	if body, err = json.Marshal(content); err != nil {
		return nil, &scimerrors.ScimErrorInvalidSyntax
	}
	return body, nil
}

func tooLong(what string) scimerrors.ScimError {
	return scimerrors.ScimErrorBadRequest(what + " is too long")
}

func checkOperation(operation map[string]any) *scimerrors.ScimError {
	path, value := "", ""
	for name, v := range operation {
		text, ok := v.(string)
		switch {
		case ok && strings.EqualFold(name, "path"):
			path = text
		case ok && strings.EqualFold(name, attrValue):
			value = name
		}
		// Without a path, the names of the attributes are parsed like one.
		inner, _ := v.(map[string]any)
		for name := range inner {
			if len(name) > maxSCIMPath {
				return new(tooLong("The name of an attribute"))
			}
		}
	}
	if len(path) > maxSCIMPath {
		return new(tooLong("A path"))
	}
	last := strings.ToLower(path[strings.LastIndexAny(path, ".:")+1:])
	if value != "" && isBoolean(last) {
		operation[value] = asBoolean(operation[value])
	}
	return nil
}

const (
	kindUsers, kindGroups = "Users", "Groups"
)

// usedAttributes are those that Sartor keeps. Providers can send any others, also in a form of their own.
var usedAttributes = map[string][]string{
	kindUsers:  {strings.ToLower(attrUserName), attrExternalID, attrDisplayName, attrActive, attrName, attrEmails},
	kindGroups: {attrDisplayName, attrExternalID, attrMembers},
}

// misplaced tells whether an attribute that isn't used says in an unusual form whether somebody is active.
// It has to be refused, or else the identity provider takes somebody for disabled who isn't. Attributes of
// other schemas can have that name too.
func misplaced(name string, value any, kind string) bool {
	if kind != kindUsers {
		return false
	}
	var values []map[string]any
	if v, ok := value.(map[string]any); ok {
		values = append(values, v)
	}
	if strings.EqualFold(name, coreSchemas[kind]) {
		values = items(value)
	} else if uri, _, _ := strings.Cut(name, "["); strings.Contains(uri, ":") && !strings.HasPrefix(strings.ToLower(uri), "urn:ietf:params:scim:schemas:core:") {
		return false
	}
	isActive := func(name string) bool {
		return strings.EqualFold(name[strings.LastIndexAny(name, ".:")+1:], attrActive)
	}
	return isActive(name) || slices.ContainsFunc(values, func(v map[string]any) bool {
		return slices.ContainsFunc(slices.Collect(maps.Keys(v)), isActive)
	})
}

// leaveUsed removes what Sartor doesn't use from an operation, and tells whether something is left. What
// can't be understood stays, so that it is refused later.
func leaveUsed(operation map[string]any, kind string) bool {
	var path string
	var value any
	for name, v := range operation {
		if strings.EqualFold(name, "path") {
			path, _ = v.(string)
		}
		if strings.EqualFold(name, attrValue) {
			value = v
		}
	}
	if path != "" {
		return strings.EqualFold(path, coreSchemas[kind]) || isUsed(path, kind) || misplaced(path, value, kind)
	}
	values, _ := value.(map[string]any)
	if len(values) == 0 {
		return true
	}
	for name, v := range maps.Clone(values) {
		if core, ok := v.(map[string]any); ok && strings.EqualFold(name, coreSchemas[kind]) {
			delete(values, name)
			maps.Copy(values, core)
		}
	}
	maps.DeleteFunc(values, func(name string, v any) bool { return !isUsed(name, kind) && !misplaced(name, v, kind) })
	return len(values) > 0
}

var coreSchemas = map[string]string{kindUsers: schema.CoreUserSchema().ID, kindGroups: schema.CoreGroupSchema().ID}

func isUsed(path, kind string) bool {
	p, err := filter.ParsePath([]byte(path))
	if err != nil {
		return true
	}
	uri := p.AttributePath.URI()
	return (uri == "" || strings.EqualFold(uri, coreSchemas[kind])) && slices.Contains(usedAttributes[kind], strings.ToLower(p.AttributePath.AttributeName))
}

func isBoolean(attribute string) bool { return attribute == attrActive || attribute == "primary" }

func asBoolean(v any) any {
	if text, ok := v.(string); ok {
		if b, err := strconv.ParseBool(strings.ToLower(text)); err == nil {
			return b
		}
	}
	return v
}

func withBooleans(v any) {
	switch v := v.(type) {
	case map[string]any:
		for name, inner := range v {
			if isBoolean(strings.ToLower(name[strings.LastIndexAny(name, ".:")+1:])) {
				v[name] = asBoolean(inner)
			}
			withBooleans(inner)
		}
	case []any:
		for _, inner := range v {
			withBooleans(inner)
		}
	}
}

// scimServer returns what answers p.
func (s *Service) scimServer(p *provider) http.Handler {
	people := schema.CoreUserSchema()
	// Nobody signs in with a password here, so it shouldn't be sent.
	people.Attributes = slices.DeleteFunc(slices.Clone(people.Attributes), func(a schema.CoreAttribute) bool { return a.Name() == "password" })
	base := scimBase{s, p}
	server, err := scim.NewServer(&scim.ServerArgs{
		ServiceProviderConfig: &scim.ServiceProviderConfig{
			MaxResults: maxSCIMPage, SupportFiltering: true, SupportPatch: true,
			AuthenticationSchemes: []scim.AuthenticationScheme{{
				Type: scim.AuthenticationTypeOauthBearerToken, Name: "Bearer token", Description: "The token in the settings of the server", Primary: true,
			}},
		},
		ResourceTypes: []scim.ResourceType{
			{
				ID: optional.NewString("User"), Name: "User", Endpoint: "/Users", Schema: people,
				SchemaExtensions: []scim.SchemaExtension{{Schema: schema.ExtensionEnterpriseUser()}}, Handler: usersHandler{base},
			},
			{ID: optional.NewString("Group"), Name: "Group", Endpoint: "/Groups", Schema: schema.CoreGroupSchema(), Handler: groupsHandler{base}},
		},
	}, scim.WithBaseURL(s.PublicURL()+PathSCIM+p.ID))
	if err != nil {
		panic(err) // It only depends on what is above.
	}
	return server
}

type scimBase struct {
	s *Service
	p *provider
}

func (h scimBase) failed(r *http.Request, err error) error {
	if err == nil {
		return nil
	}
	return h.s.scimFailed(r.Context(), h.p, err)
}

// conditions returns what a filter asks for, if it only has equal values that must all be there.
func conditions(e filter.Expression) ([]condition, error) {
	switch e := e.(type) {
	case nil:
		return nil, nil
	case *filter.LogicalExpression:
		if e.Operator != filter.AND {
			break
		}
		left, err := conditions(e.Left)
		if err != nil {
			return nil, err
		}
		right, err := conditions(e.Right)
		return append(left, right...), err
	case *filter.ValuePath:
		inner, err := conditions(e.ValueFilter)
		for i := range inner {
			inner[i].attribute = strings.ToLower(e.AttributePath.AttributeName) + "." + inner[i].attribute
		}
		return inner, err
	case *filter.AttributeExpression:
		value, ok := e.CompareValue.(string)
		if !strings.EqualFold(string(e.Operator), string(filter.EQ)) || !ok || !storable(value) {
			break
		}
		name := e.AttributePath.AttributeName
		if sub := e.AttributePath.SubAttributeName(); sub != "" {
			name += "." + sub
		}
		return []condition{{strings.ToLower(name), value}}, nil
	}
	return nil, scimError(scimerrors.ScimErrorInvalidFilter, `A filter can only have "eq" with a text, and "and"`)
}

func filterOf(params *scim.ListRequestParams) ([]condition, error) {
	if params.FilterValidator == nil {
		return nil, nil
	}
	return conditions(params.FilterValidator.GetFilter())
}

// edit is one attribute that a provider changes. where has the conditions for one of several values.
type edit struct {
	remove, add    bool
	attribute, sub string
	where          []condition
	value          any
}

// editsOf splits the operations of a PATCH into one for each attribute, in lower case.
func editsOf(operations []scim.PatchOperation) (list []edit, err error) {
	for _, o := range operations {
		if o.Path != nil {
			e, err := editOf(o.Op, o.Path, o.Value)
			if err != nil {
				return nil, err
			}
			list = append(list, e)
			continue
		}
		values, _ := o.Value.(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(values)) {
			path, err := filter.ParsePath([]byte(name))
			if err != nil {
				return nil, scimerrors.ScimErrorInvalidPath
			}
			e, err := editOf(o.Op, &path, values[name])
			if err != nil {
				return nil, err
			}
			list = append(list, e)
		}
	}
	return list, nil
}

func editOf(op string, path *filter.Path, value any) (e edit, err error) {
	e = edit{remove: op == "remove", add: op == "add", value: value, attribute: strings.ToLower(path.AttributePath.AttributeName)}
	e.sub = strings.ToLower(path.AttributePath.SubAttributeName() + path.SubAttributeName())
	if path.ValueExpression != nil {
		e.where, err = conditions(path.ValueExpression)
	}
	return e, err
}

func text(v any) string {
	s, _ := v.(string)
	return s
}

// items returns the values of an attribute that can have several.
func items(v any) (list []map[string]any) {
	switch v := v.(type) {
	case map[string]any:
		return []map[string]any{v}
	case []any:
		for _, item := range v {
			list = append(list, items(item)...)
		}
	}
	return list
}

type usersHandler struct{ scimBase }

func (u *scimUser) resource() scim.Resource {
	attributes := scim.ResourceAttributes{attrUserName: u.UserName, attrActive: u.Active}
	name := map[string]any{}
	for key, value := range map[string]string{"formatted": u.Formatted, "givenName": u.GivenName, "familyName": u.FamilyName} {
		if value != "" {
			name[key] = value
		}
	}
	if len(name) > 0 {
		attributes[attrName] = name
	}
	if u.DisplayName != "" {
		attributes["displayName"] = u.DisplayName
	}
	if len(u.Emails) > 0 {
		attributes[attrEmails] = u.Emails
	}
	return scim.Resource{
		ID: u.ID, ExternalID: optional.NewString(u.ExternalID), Attributes: attributes,
		Meta: scim.Meta{Created: new(u.CreatedAt.UTC()), LastModified: new(u.UpdatedAt.UTC())},
	}
}

func emailOf(v map[string]any) (e scimEmail) {
	e.set(v)
	return e
}

func (e *scimEmail) set(v map[string]any) {
	for name, value := range v {
		switch strings.ToLower(name) {
		case attrValue:
			e.Value = text(value)
		case attrType:
			e.Type = text(value)
		case "primary":
			e.Primary, _ = value.(bool)
		}
	}
}

func (e *scimEmail) matches(where []condition) bool {
	for _, c := range where {
		is := map[string]string{attrValue: e.Value, attrType: e.Type}[c.attribute]
		if !strings.EqualFold(is, c.value) {
			return false
		}
	}
	return true
}

// apply changes one attribute. Those that Sartor doesn't keep are ignored.
func (u *scimUser) apply(e edit) error {
	if e.remove {
		e.value = nil
	}
	switch e.attribute {
	case "username":
		u.UserName = text(e.value)
	case attrExternalID:
		u.ExternalID = text(e.value)
	case attrDisplayName:
		u.DisplayName = text(e.value)
	case attrActive:
		active, ok := e.value.(bool)
		if !ok {
			return scimError(scimerrors.ScimErrorInvalidValue, "active must be true or false")
		}
		u.Active = active
	case attrName:
		u.applyName(e)
	case attrEmails:
		return u.applyEmails(e)
	}
	return nil
}

func (u *scimUser) applyName(e edit) {
	values := map[string]any{e.sub: e.value}
	if e.sub == "" {
		values, _ = e.value.(map[string]any)
		if !e.add {
			u.Formatted, u.GivenName, u.FamilyName = "", "", ""
		}
	}
	for name, value := range values {
		switch strings.ToLower(name) {
		case "formatted":
			u.Formatted = text(value)
		case "givenname":
			u.GivenName = text(value)
		case "familyname":
			u.FamilyName = text(value)
		}
	}
}

func (u *scimUser) applyEmails(e edit) error {
	if e.where == nil && e.sub == "" {
		if !e.add {
			u.Emails = nil
		}
		for _, item := range items(e.value) {
			added := emailOf(item)
			u.Emails = slices.DeleteFunc(u.Emails, func(old scimEmail) bool { return old.Value == added.Value && old.Type == added.Type })
			if added.Primary {
				for i := range u.Emails {
					u.Emails[i].Primary = false
				}
			}
			u.Emails = append(u.Emails, added)
		}
		return nil
	}
	if slices.ContainsFunc(e.where, func(c condition) bool { return c.attribute != attrType && c.attribute != attrValue }) {
		return scimError(scimerrors.ScimErrorInvalidFilter, "One of the emails can be chosen by type and value")
	}
	if e.remove && e.sub == "" {
		u.Emails = slices.DeleteFunc(u.Emails, func(m scimEmail) bool { return m.matches(e.where) })
		return nil
	}
	if !e.remove && !slices.ContainsFunc(u.Emails, func(m scimEmail) bool { return m.matches(e.where) }) {
		// Microsoft Entra ID changes one that isn't there to add it.
		added := scimEmail{}
		for _, c := range e.where {
			added.set(map[string]any{c.attribute: c.value})
		}
		u.Emails = append(u.Emails, added)
	}
	values := map[string]any{e.sub: e.value}
	if e.sub == "" {
		values, _ = e.value.(map[string]any)
	}
	for i := range u.Emails {
		if u.Emails[i].matches(e.where) {
			u.Emails[i].set(values)
		}
	}
	u.Emails = slices.DeleteFunc(u.Emails, func(m scimEmail) bool { return m.Value == "" })
	return nil
}

// applyAll sets the attributes of a POST or a PUT.
func (u *scimUser) applyAll(attributes scim.ResourceAttributes) error {
	for name, value := range attributes {
		if err := u.apply(edit{attribute: strings.ToLower(name), value: value}); err != nil {
			return err
		}
	}
	return nil
}

func (h usersHandler) Create(r *http.Request, attributes scim.ResourceAttributes) (scim.Resource, error) {
	u := scimUser{Active: true}
	err := u.applyAll(attributes)
	if err == nil {
		u, err = h.s.createUser(r.Context(), h.p, u)
	}
	return u.resource(), h.failed(r, err)
}

func (h usersHandler) Get(r *http.Request, id string) (scim.Resource, error) {
	list, _, err := h.s.scimUsers(r.Context(), h.p, []condition{{"id", id}}, 1, 1)
	if err == nil && len(list) == 0 {
		err = noSuch(id)
	}
	if err != nil {
		return scim.Resource{}, h.failed(r, err)
	}
	return list[0].resource(), nil
}

func (h usersHandler) GetAll(r *http.Request, params scim.ListRequestParams) (scim.Page, error) {
	where, err := filterOf(&params)
	page := scim.Page{Resources: []scim.Resource{}}
	if err != nil {
		return page, h.failed(r, err)
	}
	list, total, err := h.s.scimUsers(r.Context(), h.p, where, params.StartIndex, params.Count)
	page.TotalResults = total
	for i := range list {
		page.Resources = append(page.Resources, list[i].resource())
	}
	return page, h.failed(r, err)
}

func (h usersHandler) Replace(r *http.Request, id string, attributes scim.ResourceAttributes) (scim.Resource, error) {
	u, err := h.s.changeUser(r.Context(), h.p, id, func(u *scimUser) error {
		// Whoever leaves out these two doesn't want to change them.
		u.scimProfile, u.UserName = scimProfile{}, ""
		return u.applyAll(attributes)
	})
	return u.resource(), h.failed(r, err)
}

func (h usersHandler) Delete(r *http.Request, id string) error {
	return h.failed(r, h.s.deleteUser(r.Context(), h.p, id))
}

func (h usersHandler) Patch(r *http.Request, id string, operations []scim.PatchOperation) (scim.Resource, error) {
	edits, err := editsOf(operations)
	if err != nil {
		return scim.Resource{}, h.failed(r, err)
	}
	u, err := h.s.changeUser(r.Context(), h.p, id, func(u *scimUser) error {
		for _, e := range edits {
			if err := u.apply(e); err != nil {
				return err
			}
		}
		return nil
	})
	return u.resource(), h.failed(r, err)
}

type groupsHandler struct{ scimBase }

func (g *scimGroup) resource() scim.Resource {
	attributes := scim.ResourceAttributes{"displayName": g.Name}
	if g.Members != nil {
		members := make([]map[string]string, 0, len(g.Members))
		for _, id := range g.Members {
			members = append(members, map[string]string{attrValue: id})
		}
		attributes[attrMembers] = members
	}
	out := scim.Resource{ID: g.ID, Attributes: attributes, Meta: scim.Meta{Created: new(g.CreatedAt.UTC()), LastModified: new(g.UpdatedAt.UTC())}}
	if g.ExternalID != "" {
		out.ExternalID = optional.NewString(g.ExternalID)
	}
	return out
}

// wantsMembers tells whether the answer to r has the members of groups. They can be many.
func wantsMembers(r *http.Request) bool {
	names := func(parameter string) []string {
		return strings.FieldsFunc(strings.ToLower(r.URL.Query().Get(parameter)), func(c rune) bool { return c == ',' || c == ' ' })
	}
	only := names("attributes")
	return !slices.Contains(names("excludedAttributes"), "members") &&
		(len(only) == 0 || slices.ContainsFunc(only, func(name string) bool { return strings.HasPrefix(name, "members") }))
}

func memberIDsOf(v any) (ids []string, err error) {
	for _, item := range items(v) {
		id := ""
		for name, value := range item {
			if strings.EqualFold(name, attrValue) {
				id = text(value)
			}
		}
		if id == "" || !storable(id) {
			return nil, scimError(scimerrors.ScimErrorInvalidValue, "members: each needs the id of a user as value")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func (g *scimGroup) apply(e edit) (err error) {
	switch e.attribute {
	case attrDisplayName:
		if e.remove {
			e.value = nil
		}
		g.Name = text(e.value)
	case attrExternalID:
		if e.remove {
			e.value = nil
		}
		g.ExternalID = text(e.value)
	case attrMembers:
		return g.applyMembers(e)
	}
	return nil
}

func (g *scimGroup) applyMembers(e edit) error {
	ids, err := memberIDsOf(e.value)
	switch {
	case err != nil:
		return err
	case e.where != nil && (!e.remove || e.sub != ""), e.where == nil && e.sub != "":
		return scimError(scimerrors.ScimErrorInvalidPath, "Members can only be added, removed or replaced")
	case e.where != nil:
		if len(e.where) != 1 || e.where[0].attribute != attrValue {
			return scimError(scimerrors.ScimErrorInvalidFilter, "Members can be chosen by value")
		}
		ids = []string{e.where[0].value}
	case e.remove && e.value == nil:
		g.Members = nil
		return nil
	case !e.remove && !e.add:
		g.Members = ids
		return nil
	case e.add:
		g.Members = append(g.Members, ids...)
		return nil
	}
	gone := setOf(ids)
	g.Members = slices.DeleteFunc(g.Members, func(id string) bool { return gone[id] })
	return nil
}

func (g *scimGroup) applyAll(attributes scim.ResourceAttributes) error {
	for name, value := range attributes {
		if err := g.apply(edit{attribute: strings.ToLower(name), value: value}); err != nil {
			return err
		}
	}
	return nil
}

func (h groupsHandler) Create(r *http.Request, attributes scim.ResourceAttributes) (scim.Resource, error) {
	var g scimGroup
	err := g.applyAll(attributes)
	if err == nil {
		g, err = h.s.createGroup(r.Context(), h.p, g)
	}
	return g.resource(), h.failed(r, err)
}

func (h groupsHandler) Get(r *http.Request, id string) (scim.Resource, error) {
	g, err := h.s.scimGroup(r.Context(), h.p, id, wantsMembers(r))
	return g.resource(), h.failed(r, err)
}

func (h groupsHandler) GetAll(r *http.Request, params scim.ListRequestParams) (scim.Page, error) {
	where, err := filterOf(&params)
	page := scim.Page{Resources: []scim.Resource{}}
	if err != nil {
		return page, h.failed(r, err)
	}
	list, total, err := h.s.scimGroups(r.Context(), h.p, where, params.StartIndex, params.Count, wantsMembers(r))
	page.TotalResults = total
	for i := range list {
		page.Resources = append(page.Resources, list[i].resource())
	}
	return page, h.failed(r, err)
}

func (h groupsHandler) Replace(r *http.Request, id string, attributes scim.ResourceAttributes) (scim.Resource, error) {
	g, err := h.s.changeGroup(r.Context(), h.p, id, func(g *scimGroup) error {
		g.Name, g.Members = "", nil
		return g.applyAll(attributes)
	})
	return g.resource(), h.failed(r, err)
}

func (h groupsHandler) Delete(r *http.Request, id string) error {
	return h.failed(r, h.s.deleteGroup(r.Context(), h.p, id))
}

func (h groupsHandler) Patch(r *http.Request, id string, operations []scim.PatchOperation) (scim.Resource, error) {
	edits, err := editsOf(operations)
	if err != nil {
		return scim.Resource{}, h.failed(r, err)
	}
	_, err = h.s.changeGroup(r.Context(), h.p, id, func(g *scimGroup) error {
		for _, e := range edits {
			if err := g.apply(e); err != nil {
				return err
			}
		}
		return nil
	})
	// Without attributes the answer is 204, because the group can have many members.
	return scim.Resource{}, h.failed(r, err)
}
