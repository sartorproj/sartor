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

package scan

import (
	"fmt"
	"net/http"
)

// ReadOnly returns a transport that refuses every request but GET, so that a
// scan cannot change anything whatever the credentials allow.
func ReadOnly(rt http.RoundTripper) http.RoundTripper { return readOnlyTransport{rt} }

type readOnlyTransport struct{ rt http.RoundTripper }

func (t readOnlyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("refused %s %s: a scan is read-only", req.Method, req.URL.Path)
	}
	return t.rt.RoundTrip(req)
}

// WrappedRoundTripper returns the transport below this one.
func (t readOnlyTransport) WrappedRoundTripper() http.RoundTripper { return t.rt }
