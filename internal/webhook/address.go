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
	"errors"
	"net/url"

	"github.com/sartorproj/sartor/internal/safehttp"
)

// Networks says which addresses webhooks can be sent to.
type Networks = safehttp.Networks

// parseURL is that of networks, with errors that name the flags for webhooks.
func parseURL(networks Networks, raw string) (*url.URL, error) {
	u, err := networks.ParseURL(raw)
	switch {
	case errors.Is(err, safehttp.ErrUnencrypted):
		return nil, invalidf("the URL must start with https://. " +
			"http:// is only for the networks in --webhook-allowed-networks, and there are none")
	case errors.Is(err, safehttp.ErrAddress):
		return nil, invalidf("webhooks can't be sent to this address. " +
			"--webhook-allowed-networks can allow some that aren't on the public internet")
	case err != nil:
		return nil, invalidf("%s", err)
	}
	return u, nil
}
