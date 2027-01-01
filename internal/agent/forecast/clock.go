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

package forecast

import "net/http"

// clockReader is a transport to the API server of the cluster.
type clockReader struct {
	store *Store
	next  http.RoundTripper
}

// ReadClock returns a transport that compares the clock with the time in each response.
func (s *Store) ReadClock(next http.RoundTripper) http.RoundTripper { return clockReader{s, next} }

func (c clockReader) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := c.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if t, err := http.ParseTime(response.Header.Get("Date")); err == nil {
		c.store.SetClusterTime(t)
	}
	return response, nil
}
