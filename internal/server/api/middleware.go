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

package api

import (
	"cmp"
	"crypto/rand"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// CORSMiddleware adds CORS headers for the allowed origins. An empty list
// disables CORS (same-origin only); "*" must be listed explicitly to allow
// any origin. Preflight requests are answered here, so this middleware must
// wrap auth.Middleware: browsers never send X-API-Key on a preflight.
func CORSMiddleware(allowedOrigins []string, next http.Handler) http.Handler {
	allowAny := slices.Contains(allowedOrigins, "*")
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		allowed[strings.TrimSuffix(o, "/")] = true
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""

		if origin != "" && len(allowedOrigins) > 0 {
			w.Header().Add("Vary", "Origin")
			if allowAny || allowed[origin] {
				if allowAny {
					w.Header().Set("Access-Control-Allow-Origin", "*")
				} else {
					w.Header().Set("Access-Control-Allow-Origin", origin)
				}
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-API-Key, Authorization, Mcp-Protocol-Version")
				w.Header().Set("Access-Control-Max-Age", "600")
			}
		}

		if preflight && origin != "" {
			// Disallowed origins get no CORS headers, so the browser blocks them.
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// ParseOrigins splits a comma-separated origin list, dropping empty entries.
func ParseOrigins(value string) []string {
	var origins []string
	for _, o := range strings.Split(value, ",") {
		if o = strings.TrimSpace(o); o != "" {
			origins = append(origins, o)
		}
	}
	return origins
}

// RequestIDHeader has the id of the request in the audit log.
const RequestIDHeader = "X-Request-Id"

// RequestMiddleware gives each request an id, and finds out where it came from for the audit
// log. trustedProxies is how many proxies are in front of the server, each of which adds the
// address of the one before it to X-Forwarded-For. What stands before those is forged easily.
func RequestMiddleware(trustedProxies int, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := "req_" + strings.ToLower(rand.Text())
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(audit.WithRequest(r.Context(), audit.Request{ID: id, Address: addressOf(r, trustedProxies)})))
	})
}

func addressOf(r *http.Request, trustedProxies int) string {
	direct := address(r.RemoteAddr)
	if trustedProxies < 1 {
		return direct
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	if len(hops) < trustedProxies {
		return direct
	}
	return cmp.Or(address(strings.TrimSpace(hops[len(hops)-trustedProxies])), direct)
}

// address returns the IP address in s, which can have a port, or "" without one.
func address(s string) string {
	if withPort, err := netip.ParseAddrPort(s); err == nil {
		return withPort.Addr().Unmap().WithZone("").String()
	}
	ip, err := netip.ParseAddr(s)
	if err != nil {
		return ""
	}
	return ip.Unmap().WithZone("").String()
}

// WrapHandler applies the server middleware in the required order: CORS
// outermost (so preflights are answered without credentials), then what was
// removed, then API key authentication when keys are configured.
func WrapHandler(next http.Handler, keys auth.Keys, corsOrigins []string) http.Handler {
	next = Gone(auth.Middleware(keys, next))
	if len(corsOrigins) > 0 {
		next = CORSMiddleware(corsOrigins, next)
	}
	return next
}
