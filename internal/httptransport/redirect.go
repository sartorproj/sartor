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

package httptransport

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const https = "https"

// NewClient returns a client for requests with credentials, which the caller
// or rt can add. It follows a redirect only to the same scheme, host name and
// port, or from http to https on the same host name. Other redirects are
// errors that name both servers. So is a redirect that net/http would follow
// with a GET instead of a write, because the answer would look like a success.
//
// The errors of net/http quote the whole address of a redirect. Redirects are
// therefore followed below the returned client, which only knows the address
// that the caller asked for.
func NewClient(rt http.RoundTripper, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: redirectFollower{&http.Client{Transport: sameServer{rt}}},
		Timeout:   timeout,
	}
}

// redirectFollower answers a request with the answer after all redirects.
type redirectFollower struct{ client *http.Client }

func (f redirectFollower) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := f.client.Do(req)
	if err != nil {
		if quoting, ok := errors.AsType[*url.Error](err); ok {
			err = quoting.Err
		}
		return nil, err
	}
	return resp, nil
}

// sameServer turns redirects to another server into errors.
type sameServer struct{ rt http.RoundTripper }

func (s sameServer) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		err := checkRedirect(req.URL, resp.Header.Get("Location"))
		keepsMethod := resp.StatusCode == http.StatusTemporaryRedirect || resp.StatusCode == http.StatusPermanentRedirect
		if err == nil && !keepsMethod && req.Method != http.MethodGet && req.Method != http.MethodHead {
			err = fmt.Errorf("%s redirects a %s request with status %d, which is not followed because the request would be lost; "+
				"configure the address after the redirect", server(req.URL), req.Method, resp.StatusCode)
		}
		if err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
	}
	return resp, nil
}

func checkRedirect(from *url.URL, location string) error {
	to, err := from.Parse(location)
	if err != nil || location == "" || to.Hostname() == "" || to.Scheme != "http" && to.Scheme != https {
		return fmt.Errorf("%s redirects without a valid address", server(from))
	}
	if strings.EqualFold(from.Hostname(), to.Hostname()) &&
		(from.Scheme == to.Scheme && port(from) == port(to) || from.Scheme == "http" && to.Scheme == https) {
		return nil
	}
	return fmt.Errorf("%s redirects to %s, which is not followed because the credentials would be sent there; "+
		"if the server moved, configure its new address", server(from), server(to))
}

func server(u *url.URL) string { return u.Scheme + "://" + u.Host }

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == https {
		return "443"
	}
	return "80"
}
