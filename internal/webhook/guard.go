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

package webhook

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	schemeHTTP  = "http"
	schemeHTTPS = "https"
	maxURL      = 2048
	// sendTimeout is for everything, from looking up the name to the answer.
	sendTimeout = 10 * time.Second
)

// Networks says which addresses webhooks can be sent to. The zero value allows
// what is on the public internet.
type Networks struct {
	// Allowed are networks that are refused otherwise, such as private ones.
	Allowed []netip.Prefix
	// Denied are refused even if they are in Allowed.
	Denied []netip.Prefix
}

// ParseNetworks reads a comma-separated list such as "10.1.0.0/16,192.0.2.7".
func ParseNetworks(list string) (networks []netip.Prefix, err error) {
	for item := range strings.SplitSeq(list, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		network, err := netip.ParsePrefix(item)
		if err != nil {
			address, addressErr := netip.ParseAddr(item)
			if addressErr != nil || address.Zone() != "" {
				return nil, fmt.Errorf("%q is not a network such as 10.1.0.0/16", item)
			}
			network = netip.PrefixFrom(address, address.BitLen())
		}
		if network.Addr().Is4In6() {
			return nil, fmt.Errorf("write %q as an IPv4 network", item)
		}
		networks = append(networks, network.Masked())
	}
	return networks, nil
}

func prefixes(list ...string) (networks []netip.Prefix) {
	for _, network := range list {
		networks = append(networks, netip.MustParsePrefix(network))
	}
	return networks
}

var (
	// neverAllowed has the addresses at which clouds tell the machines in them
	// their credentials, and those that only mean something on one machine.
	neverAllowed = prefixes(
		"0.0.0.0/8", "169.254.0.0/16", "168.63.129.16/32", "100.100.100.200/32", "192.0.0.192/32",
		"::/128", "fe80::/10", "fd00:ec2::254/128", "fd20:ce::254/128",
	)
	// notPublic are the networks that aren't on the public internet, or that
	// lead somewhere else than they seem to.
	notPublic = prefixes(
		"10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24",
		"192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/3",
		"::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "5f00::/16",
		"fc00::/7", "fec0::/10", "ff00::/8",
	)
	// translated has IPv4 addresses in the last four bytes.
	translated = netip.MustParsePrefix("64:ff9b::/96")
)

func contain(networks []netip.Prefix, address netip.Addr) bool {
	for _, network := range networks {
		if network.Contains(address) {
			return true
		}
	}
	return false
}

// permit tells whether something can be sent to the address. Without encryption
// that is only so for the networks somebody has allowed.
func (n Networks) permit(address netip.Addr, scheme string) bool {
	address = address.Unmap().WithZone("")
	if translated.Contains(address) {
		b := address.As16()
		if !n.permit(netip.AddrFrom4([4]byte(b[12:])), schemeHTTPS) {
			return false
		}
	}
	server, err := netip.ParseAddr(os.Getenv("KUBERNETES_SERVICE_HOST"))
	switch {
	case !address.IsValid(), contain(neverAllowed, address), contain(n.Denied, address), err == nil && server.Unmap() == address:
		return false
	case contain(n.Allowed, address):
		return true
	}
	return scheme == schemeHTTPS && !contain(notPublic, address)
}

// parseURL checks what can be said about a URL before anything is sent to it.
// Where its name leads is checked every time, because that can change.
func (n Networks) parseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case len(raw) > maxURL:
		return nil, invalidf("the URL is longer than %d characters", maxURL)
	case err != nil || u.Hostname() == "" || u.Opaque != "":
		return nil, invalidf("the URL can't be read") // the error quotes it
	case u.User != nil || strings.Contains(raw, "#"):
		return nil, invalidf("the URL can't have a user, a password or a fragment")
	case u.Scheme == schemeHTTP && len(n.Allowed) == 0:
		return nil, invalidf("the URL must start with https://. " +
			"http:// is only for the networks in --webhook-allowed-networks, and there are none")
	case u.Scheme != schemeHTTP && u.Scheme != schemeHTTPS:
		return nil, invalidf("the URL must start with https://")
	}
	if address, err := netip.ParseAddr(u.Hostname()); err == nil && !n.permit(address, u.Scheme) {
		return nil, invalidf("webhooks can't be sent to this address. " +
			"--webhook-allowed-networks can allow some that aren't on the public internet")
	}
	return u, nil
}

// errRefusedAddress is the error of an address that Networks doesn't permit.
var errRefusedAddress = errors.New("the address is not allowed")

// client returns a client that connects only to addresses that are permitted. It
// looks at the address of the connection itself, so it doesn't matter what a
// name meant a moment ago. It never follows redirects and uses no proxy.
func (n Networks) client(scheme string, resolver *net.Resolver) *http.Client {
	dialer := &net.Dialer{Resolver: resolver, Control: func(_, address string, _ syscall.RawConn) error {
		to, err := netip.ParseAddrPort(address)
		if err != nil || !n.permit(to.Addr(), scheme) {
			return errRefusedAddress
		}
		return nil
	}}
	return &http.Client{
		Timeout: sendTimeout,
		Transport: &http.Transport{
			DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// describe says what went wrong without quoting the error, which could have
// parts of the URL or of what the receiver sent.
func describe(err error) string {
	var (
		name        *net.DNSError
		certificate *tls.CertificateVerificationError
		authority   x509.UnknownAuthorityError
		record      tls.RecordHeaderError
		alert       tls.AlertError
		network     net.Error
	)
	switch {
	case errors.Is(err, errRefusedAddress):
		return "The address isn't allowed"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return fmt.Sprintf("There was no answer within %s", sendTimeout)
	case errors.As(err, &name):
		return "The name of the host can't be looked up"
	case errors.As(err, &certificate), errors.As(err, &authority):
		return "The certificate isn't valid"
	case errors.As(err, &record), errors.As(err, &alert):
		return "There is no encrypted connection"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "The connection was refused"
	}
	return "The connection failed"
}
