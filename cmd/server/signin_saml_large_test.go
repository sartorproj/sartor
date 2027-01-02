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

package main

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/beevik/etree"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// samlSend is a browser that has begun a sign-in, and what its identity provider answered.
type samlSend struct {
	cookie, state, xml string
}

func (s *samlServer) sender(t *testing.T) samlSend {
	t.Helper()
	client := samlClient(t)
	form, _ := s.begin(t, client, "main", s.f)
	raw, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
	require.NoError(t, err)
	c := s.pendingCookie(t, client)
	return samlSend{c.Name + "=" + c.Value, form.Get("RelayState"), string(raw)}
}

// body is the form with an answer.
func (f samlSend) body(xml string) string {
	return "RelayState=" + url.QueryEscape(f.state) + "&SAMLResponse=" +
		strings.ReplaceAll(base64.StdEncoding.EncodeToString([]byte(xml)), "+", "%2B")
}

func (s *samlServer) send(f samlSend, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v2/saml/main/acs", body)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if f.cookie != "" {
		req.Header.Set("Cookie", f.cookie)
	}
	rec := httptest.NewRecorder()
	s.g.ServeHTTP(rec, req)
	return rec
}

// largest returns the form with the longest answer that is still taken, about.
func (f samlSend) largest(answer func(n int) string) string {
	few, more := len(answer(100)), len(answer(200))
	n := 100 + (signin.MaxSAMLResponse*3/4-few)*100/(more-few)
	for {
		if body := f.body(answer(n)); len(body) <= signin.MaxSAMLResponse {
			return body
		}
		n -= n/100 + 1
	}
}

// worstSAML has the largest answers that anybody can send who has begun a sign-in, in the forms that
// take the longest to read.
func worstSAML(t *testing.T, s *samlServer, f samlSend) map[string]string {
	t.Helper()
	inside := func(junk func(n int) string) string {
		end := strings.LastIndex(f.xml, "</")
		return f.largest(func(n int) string { return f.xml[:end] + junk(n) + f.xml[end:] })
	}
	signature := samlSignRE.FindString(f.xml)
	assertion := samlAssertionRE.FindString(f.xml)
	groups := func(length int) func(a *etree.Element) {
		return func(a *etree.Element) {
			many := make([]string, 900)
			for i := range many {
				many[i] = fmt.Sprintf("%0*d", length, i)
			}
			samlAttribute(a, "groups", many...)
		}
	}
	valid := resign(t, f.xml, s.f.key, s.f.cert, groups(700))
	unsigned := samlSignRE.ReplaceAllString(f.xml, "")
	return map[string]string{
		"many elements":     inside(func(n int) string { return strings.Repeat("<a/>", n) }),
		"deep":              inside(func(n int) string { return strings.Repeat("<a>", n) + strings.Repeat("</a>", n) }),
		"elements and text": inside(func(n int) string { return strings.Repeat("a<b/>", n) }),
		"short comments":    inside(func(n int) string { return strings.Repeat("<!---->", n) }),
		"wide elements":     inside(func(n int) string { return strings.Repeat("<a"+numbered(` a%d=""`, 100)+"/>", n) }),
		"elements with names": inside(func(n int) string {
			return "<x" + numbered(` xmlns:a%d="b"`, 55) + ">" + strings.Repeat("<a1:a/>", n) + "</x>"
		}),
		"elements with names inside": inside(func(n int) string {
			return "<x" + numbered(` xmlns:a%d="b"`, 55) + ">" + strings.Repeat("<a>", 50) + strings.Repeat("<a/>", n) + strings.Repeat("</a>", 50) + "</x>"
		}),
		"only elements": f.largest(func(n int) string { return "<a>" + strings.Repeat("<b/>", n) + "</a>" }),
		"elements, unsigned": f.largest(func(n int) string {
			e := strings.LastIndex(unsigned, "</")
			return unsigned[:e] + strings.Repeat("<b/>", n) + unsigned[e:]
		}),
		"only deep":       f.largest(func(n int) string { return strings.Repeat("<a>", n) + strings.Repeat("</a>", n) }),
		"many attributes": inside(func(n int) string { return "<a" + numbered(` a%d=""`, n) + "/>" }),
		"many namespaces": inside(func(n int) string { return "<a" + numbered(` xmlns:a%d="b"`, n) + "/>" }),
		"deep namespaces": inside(func(n int) string { return numbered(`<a xmlns:a%d="b">`, n) + strings.Repeat("</a>", n) }),
		"references":      inside(func(n int) string { return strings.Repeat("&#65;", n) }),
		"many signatures": inside(func(n int) string { return strings.Repeat(signature, n) }),
		"many assertions": f.largest(func(n int) string {
			e := strings.LastIndex(unsigned, "</")
			return unsigned[:e] + strings.Repeat(assertion, n) + unsigned[e:]
		}),
		"wide root": f.largest(func(n int) string {
			return strings.Replace(f.xml, " ID=", numbered(` xmlns:a%d="b"`, n)+" ID=", 1)
		}),
		"long text":              inside(func(n int) string { return strings.Repeat("a", n) }),
		"groups, wrongly signed": f.body(strings.Replace(valid, "0899<", "0898<", 1)),
		"signed by another":      f.body(resign(t, f.xml, s.other.key, s.other.cert, groups(700))),
		"many parameters":        "RelayState=" + f.state + strings.Repeat("&a", signin.MaxSAMLResponse/2-100),
		"few parameters":         "RelayState=" + f.state + strings.Repeat("&a", 9000) + "&SAMLResponse=" + strings.Repeat("QUFB", 250000),
		"rightly signed":         f.body(valid),
	}
}

func numbered(format string, n int) string {
	var all strings.Builder
	for i := range n {
		fmt.Fprintf(&all, format, i)
	}
	return all.String()
}

// TestAttack_SAML_LargeAnswers sends the largest answers that somebody can who has begun a sign-in. None
// may take long or much memory.
func TestAttack_SAML_LargeAnswers(t *testing.T) {
	s := newSAMLServer(t)
	f := s.sender(t)
	for name, body := range worstSAML(t, s, f) {
		require.LessOrEqual(t, len(body), signin.MaxSAMLResponse, name)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		rec := s.send(f, strings.NewReader(body))
		runtime.ReadMemStats(&after)
		if name == "rightly signed" {
			assert.Equal(t, signintest.PublicURL+"/workloads", rec.Header().Get("Location"), name)
		} else {
			assert.Contains(t, rec.Header().Get("Location"), "/sign-in?error=", name)
		}
		// Everything that was allocated, also what isn't in use at the same time.
		assert.Less(t, (after.TotalAlloc-before.TotalAlloc)>>20, uint64(200), "%s: MiB", name)
	}
	assert.Equal(t, 1, s.usersWith(t, "alice-persistent-id"), "only the rightly signed one signed in")
}

// counted tells how much of a body was read.
type counted struct {
	io.Reader
	n atomic.Int64
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// TestAttack_SAML_UnreadAnswers sends answers without a sign-in that this server has begun. They aren't read.
func TestAttack_SAML_UnreadAnswers(t *testing.T) {
	s := newSAMLServer(t)
	f := s.sender(t)
	name, value, _ := strings.Cut(f.cookie, "=")
	other := samlClient(t)
	_, _ = s.begin(t, other, "other", s.other)
	atOther := s.pendingCookie(t, other)
	// Not one of the last characters, because some of their bits don't count.
	changed := []byte(value)
	if changed[0]++; value[0] != 'A' {
		changed[0] = 'A'
	}
	for what, cookie := range map[string]string{
		"no cookie": "", "an empty one": name + "=", "not one of ours": name + "=" + strings.Repeat("A", len(value)),
		"changed":              name + "=" + string(changed),
		"for another provider": atOther.Name + "=" + atOther.Value, "with another name": "sartor-login=" + value,
	} {
		body := &counted{Reader: strings.NewReader(f.body(f.xml))}
		rec := s.send(samlSend{cookie: cookie}, body)
		assert.Equal(t, refusedWith("expired"), rec.Header().Get("Location"), what)
		assert.Zero(t, body.n.Load(), what)
	}
	body := &counted{Reader: strings.NewReader(strings.Repeat("a", 3*signin.MaxSAMLResponse))}
	assert.Equal(t, refusedWith("failed"), s.send(f, body).Header().Get("Location"))
	assert.LessOrEqual(t, body.n.Load(), int64(signin.MaxSAMLResponse+1), "it reads no more than an answer can have")
}

// TestAttack_SAML_SlowAnswers has senders of large answers that never end. Those of other people still count.
func TestAttack_SAML_SlowAnswers(t *testing.T) {
	s := newSAMLServer(t)
	f := s.sender(t)
	var all sync.WaitGroup
	ends := make([]*io.PipeWriter, 0, 4)
	for range 4 {
		from, to := io.Pipe()
		ends = append(ends, to)
		all.Go(func() { s.send(f, from) })
		_, err := to.Write([]byte(strings.Repeat("a", 100<<10)))
		require.NoError(t, err)
	}
	client := samlClient(t)
	form, acs := s.begin(t, client, "main", s.f)
	samlSignedIn(t, s.post(t, client, acs, form))

	rec := s.send(f, strings.NewReader(strings.Repeat("a", 100<<10)))
	assert.Equal(t, refusedWith("busy"), rec.Header().Get("Location"))
	assert.Empty(t, rec.Result().Cookies(), "the sign-in goes on")
	for _, end := range ends {
		_ = end.CloseWithError(io.ErrUnexpectedEOF)
	}
	all.Wait()
	rec = s.send(f, strings.NewReader(strings.Repeat("a", 100<<10)))
	assert.Equal(t, refusedWith("expired"), rec.Header().Get("Location"), "there is room again")
}
