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
	"fmt"
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/messages"
	"github.com/sartorproj/sartor/internal/server/auth"
)

func TestMessages(t *testing.T) {
	db := databasetest.New(t)
	store := messages.NewStore(db, &integration.Set{})
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		for i := range 3 {
			m := messages.Message{Key: fmt.Sprint(i), To: messages.Destination{Integration: "slack"}, Content: integration.Message{Title: fmt.Sprint("title ", i)}}
			if i == 2 {
				m.To = messages.Destination{Integration: "teams", Channel: "C1"}
			}
			if err := store.Put(t.Context(), tx, m); err != nil {
				return err
			}
		}
		_, err := tx.Exec(t.Context(), "UPDATE messages SET state = 'failed', attempts = 1, finished_at = now(), error_code = 'rejected', error = 'no such channel' WHERE key = '0'")
		return err
	}))
	c := newTester(t, Options{Database: db})
	admin := newKey(t, db, access.Admin)

	var page MessageList
	c.get("/messages?pageSize=2", &page, admin...)
	require.Len(t, page.Items, 2)
	require.NotNil(t, page.NextPageToken)
	newest := page.Items[0]
	assert.Equal(t, "title 2", newest.Title)
	assert.Equal(t, "C1", *newest.Destination)
	assert.Equal(t, MessageState("pending"), newest.State)
	assert.NotNil(t, newest.NextAttemptAt)
	assert.Nil(t, newest.Error)
	assert.Nil(t, newest.Alert)
	assert.Nil(t, page.Items[1].Destination)
	next := *page.NextPageToken

	page = MessageList{}
	c.get("/messages?pageSize=2&pageToken="+next, &page, admin...)
	require.Len(t, page.Items, 1)
	assert.Nil(t, page.NextPageToken)
	oldest := page.Items[0]
	assert.Equal(t, MessageState("failed"), oldest.State)
	assert.Equal(t, "no such channel", *oldest.Error)
	assert.Nil(t, oldest.NextAttemptAt)
	assert.NotNil(t, oldest.FinishedAt)
	c.problem("/messages?state=failed&pageToken="+next, http.StatusBadRequest, auth.CodeInvalidPageToken, admin...)

	for query, want := range map[string]int{"integration=slack": 2, "state=pending": 2, "integration=slack&state=pending": 1, "alert=a": 0} {
		page = MessageList{}
		c.get("/messages?"+query, &page, admin...)
		assert.Len(t, page.Items, want, query)
	}
	c.problem("/messages?state=x", http.StatusBadRequest, auth.CodeInvalidParameter, admin...)
	c.problem("/messages?pageSize=0", http.StatusBadRequest, auth.CodeInvalidParameter, admin...)

	for name, key := range map[string][]string{
		"admin of a cluster": newKey(t, db, access.Admin, "east"), "viewer": newKey(t, db, access.Viewer),
		"operator of a namespace": keyFor(t, db, apikey.Key{Role: access.Operator, Clusters: []string{"east"}, Namespaces: []string{"shop"}}),
	} {
		c.problemOf(c.send(http.MethodGet, "/messages", key...), name, http.StatusForbidden, auth.CodeForbidden)
	}
	c.problem("/messages", http.StatusUnauthorized, auth.CodeKeyRequired)
	_, err := db.Exec(t.Context(), "ALTER TABLE messages RENAME TO gone")
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, c.send(http.MethodGet, "/messages", admin...).Code)
	newTesterWithKey(t, Options{}).problem("/messages", http.StatusNotImplemented, auth.CodeDatabaseRequired)
}

func TestMessages_Feature(t *testing.T) {
	db := databasetest.New(t)
	provider := integration.Provider{
		Descriptor: integration.Descriptor{ID: "chat", Name: "Chat", Kinds: []integration.Kind{integration.Messaging}, Settings: []integration.Setting{{Variable: "SARTOR_CHAT_TOKEN", Required: true}}},
		New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return messenger{}, nil },
	}
	lookup := func(name string) (string, bool) { return "x", name == "SARTOR_CHAT_TOKEN" }
	chats := integration.Load([]integration.Provider{provider}, lookup, integration.Deps{})
	missing := func(o Options) string {
		var info ServerInfo
		newTesterWithKey(t, o).get("/server-info", &info)
		for _, m := range info.Missing {
			if m.Feature == "messages" {
				return m.Reason
			}
		}
		return ""
	}
	assert.Contains(t, missing(Options{Integrations: checks.New(chats, nil, logr.Discard())}), "PostgreSQL")
	assert.Contains(t, missing(Options{Database: db}), "No integration")
	assert.Empty(t, missing(Options{Database: db, Integrations: checks.New(chats, db, logr.Discard())}))
}

type messenger struct {
	tool
	integration.Messenger
}

func (messenger) Check(context.Context) error { return nil }
