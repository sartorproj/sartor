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

package clickhouse

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sartorproj/sartor/internal/httptransport/redirecttest"
)

func TestRedirectsAreNotFollowed(t *testing.T) {
	for _, err := range redirecttest.NotFollowed(t, func(t *testing.T, _ *httptest.Server, address string) error {
		t.Helper()
		return newTestClient(t, Config{URL: address, Username: "user", Password: "example-password", InsecureSkipVerify: true}).CheckConnection(t.Context())
	}) {
		assert.ErrorContains(t, err, "ClickHouse query containerUsage failed: HTTP 30")
	}
}
