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
	"flag"
	"fmt"

	"github.com/sartorproj/sartor/internal/safehttp"
	"github.com/sartorproj/sartor/internal/webhook"
)

// webhookFlags say where webhooks can be sent to.
type webhookFlags struct{ allowed, denied string }

func (f *webhookFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.allowed, "webhook-allowed-networks", "",
		"Comma-separated networks that webhooks and integrations can reach although they aren't on the public internet, "+
			"such as 10.1.2.0/24. Only these can be reached with http:// too. Metadata services of clouds are never allowed.")
	fs.StringVar(&f.denied, "webhook-denied-networks", "",
		"Comma-separated networks that webhooks and integrations can't reach, also when --webhook-allowed-networks has them.")
}

// options returns the networks, and what encrypts the secrets, or nil without a key.
func (f *webhookFlags) options(key string) (networks webhook.Networks, sealer *webhook.Sealer, err error) {
	if networks.Allowed, err = safehttp.ParseNetworks(f.allowed); err != nil {
		return networks, nil, fmt.Errorf("--webhook-allowed-networks: %w", err)
	}
	if networks.Denied, err = safehttp.ParseNetworks(f.denied); err != nil {
		return networks, nil, fmt.Errorf("--webhook-denied-networks: %w", err)
	}
	if key == "" {
		return networks, nil, nil
	}
	sealer, err = webhook.NewSealer(key)
	return networks, sealer, err
}
