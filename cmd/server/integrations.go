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
	"os"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	_ "github.com/sartorproj/sartor/internal/integration/all" // registers the providers
	"github.com/sartorproj/sartor/internal/integration/checks"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// wireIntegrations makes the integrations that have settings. Wrong settings turn off only
// the integration they belong to, and the API says why. db can be nil.
func wireIntegrations(networks safehttp.Networks, db *database.DB, log logr.Logger) *checks.Checks {
	log = log.WithName("integrations")
	set := integration.Load(integration.All(), os.LookupEnv, integration.Deps{
		HTTP: safehttp.NewClient(networks, nil, "sartor/"+version), Clock: time.Now, Log: log,
	})
	for _, c := range set.All() {
		switch {
		case c.Err != nil:
			log.Error(c.Err, "An integration is off, because its settings are wrong", "integration", c.Descriptor.ID)
		case c.Instance != nil:
			log.Info("Integration enabled", "integration", c.Descriptor.ID)
		}
	}
	return checks.New(set, db, log)
}
