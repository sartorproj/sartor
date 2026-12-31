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
	"strconv"

	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func (h *handler) ListMessages(ctx context.Context, r ListMessagesRequestObject) (ListMessagesResponseObject, error) {
	if h.messages == nil {
		return nil, needsDatabase("Messages")
	}
	// Messages without an alert have no cluster, so a key for some of them isn't enough.
	switch limited, err := administrator(ctx); {
	case err != nil:
		return nil, err
	case limited != nil:
		return nil, &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: "This needs the role admin for all clusters"}
	}
	p := r.Params
	size, err := pageSize(p.PageSize)
	if err != nil {
		return nil, err
	}
	token := p.PageToken
	p.PageSize, p.PageToken = nil, nil
	query := queryHash("messages", p)
	last, err := decodePageToken[int64](token, query)
	if err != nil {
		return nil, err
	}
	found, err := h.messages.List(ctx, messages.Query{
		Integration: value(p.Integration, ""), Alert: value(p.Alert, ""), State: string(value(p.State, "")), Before: value(last, 0), Limit: size + 1,
	})
	if err != nil {
		return nil, err
	}
	list := ListMessages200JSONResponse{Items: []Message{}}
	if len(found) > size {
		found = found[:size]
		if list.NextPageToken, err = encodePageToken(query, found[size-1].ID); err != nil {
			return nil, err
		}
	}
	for _, m := range found {
		list.Items = append(list.Items, messageOf(&m))
	}
	return list, nil
}

func messageOf(m *messages.Status) Message {
	return Message{
		ID: strconv.FormatInt(m.ID, 10), Integration: m.To.Integration, Destination: optional(m.To.Channel), Alert: optional(m.Alert),
		Title: m.Title, State: MessageState(m.State), Attempts: m.Attempts, Error: optional(m.Error),
		CreatedAt: m.CreatedAt.UTC(), NextAttemptAt: utcOf(m.NextAttemptAt), FinishedAt: utcOf(m.FinishedAt),
	}
}
