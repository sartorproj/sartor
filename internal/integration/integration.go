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

// Package integration has the interfaces between Sartor and the services around it:
// where messages go, where alerts come from and are sent on to, and where logs are.
//
// A provider is a package below this one that registers a Provider, so nothing else has
// to know its name. Providers get their settings and
// their HTTP client from here, and keep nothing: they translate between a service and
// the types of this package. What to send, to store or to try again is decided by those
// who use them.
//
// Nothing in here can change a workload, and no interface has a method for changing
// something in a service, besides posting a message and sending an alert.
package integration

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/safehttp"
)

// Kind is what an integration is for. An Instance implements the interfaces of all its
// kinds.
type Kind string

// The kinds. The metrics have their own registry in internal/metrics/factory, because
// they are configured by the Atelier.
const (
	Messaging Kind = "messaging" // Messenger
	Alerts    Kind = "alerts"    // Receiver, and Refresher if it can
	Logs      Kind = "logs"      // LogReader
	Metrics   Kind = "metrics"
	// Forwarding sends alerts on to a service that routes them.
	Forwarding Kind = "forwarding" // Forwarder, and StateReader if it can
	// Promotions are collected by the agents.
	Promotions Kind = "promotions"
)

// Descriptor says what a provider is. The API, the documentation and the checks of the
// configuration are made from it.
type Descriptor struct {
	// ID is such as "slack". It is stored and part of addresses, so it never changes.
	ID string
	// Name is for people.
	Name  string
	Kinds []Kind
	// DocsURL says how to set it up.
	DocsURL  string
	Settings []Setting
	// Rights are what the credential has to be allowed, in the words of the service.
	Rights []string
}

// Setting is an environment variable of the server.
type Setting struct {
	// Variable is such as "SARTOR_SLACK_BOT_TOKEN".
	Variable string
	// Secret means that the value is never in an answer, a log, or the audit log. A
	// secret can also be in the file that is named in the variable with _FILE added.
	Secret bool
	// Required settings make the provider configured: without any of them it is off.
	Required bool
	// Alternative settings do that too, but one of them is enough.
	Alternative bool
	Default     string
	// Help is for people.
	Help string
}

// Env has the settings of one provider.
type Env interface {
	// Get returns the value, its default if it isn't set, or "". It panics for a
	// variable that isn't one of the settings.
	Get(variable string) string
}

// Deps is what every provider can use.
type Deps struct {
	// HTTP is the only way to send a request.
	HTTP  *safehttp.Client
	Clock func() time.Time
	Log   logr.Logger
}

// Provider makes instances.
type Provider struct {
	Descriptor Descriptor
	// New checks the settings and sends nothing. It is only called when all that are
	// required are set. Its errors name the variable, and never quote a value.
	New func(Env, Deps) (Instance, error)
}

// Instance is an integration that is configured. It is safe for concurrent use.
type Instance interface {
	// Check asks the service for something harmless, to see that the credential works
	// and has all its rights. It never sends a message, and nobody notices it.
	Check(ctx context.Context) error
}

// Passive is for instances that may have nothing to ask, such as a receiver without a
// credential for the API of its service, or a messenger that could only post. They count
// as connected once something was received or sent: see Signal and Delivered in checks.
type Passive interface {
	// CanCheck says whether Check can tell anything. Otherwise nobody calls it.
	CanCheck() bool
}

// CanCheck tells whether Check can tell anything.
func CanCheck(i Instance) bool {
	p, ok := i.(Passive)
	return !ok || p.CanCheck()
}

var (
	mu        sync.Mutex
	providers = map[string]Provider{}
)

var (
	idRE       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	variableRE = regexp.MustCompile(`^SARTOR_[A-Z0-9]+(_[A-Z0-9]+)*$`)
	// reserved are used for something else in the API.
	reserved = []string{"routes", "test", "prometheus", "kargo"}
)

// Register makes a provider known. It is called while the program starts, and panics
// if something is wrong with the descriptor, or if an id or a variable is taken.
func Register(p Provider) {
	mu.Lock()
	defer mu.Unlock()
	if err := check(p, providers); err != nil {
		panic(fmt.Sprintf("integration %q: %v", p.Descriptor.ID, err))
	}
	providers[p.Descriptor.ID] = p
}

// Validate returns what Register would panic with if p was the only provider.
func Validate(p Provider) error { return check(p, nil) }

func check(p Provider, others map[string]Provider) error {
	d := p.Descriptor
	switch {
	case !idRE.MatchString(d.ID) || slices.Contains(reserved, d.ID):
		return fmt.Errorf("the id can't be used")
	case d.Name == "" || len(d.Kinds) == 0 || p.New == nil:
		return fmt.Errorf("it needs a name, a kind and New")
	case !strings.HasPrefix(d.DocsURL, "https://"):
		return fmt.Errorf("it needs the URL of its documentation")
	case !slices.ContainsFunc(d.Settings, func(s Setting) bool { return s.Required || s.Alternative }):
		return fmt.Errorf("it needs a required setting, because it would always be on otherwise")
	}
	if _, taken := others[d.ID]; taken {
		return fmt.Errorf("it is registered twice")
	}
	seen := map[string]string{}
	for id, other := range others {
		for _, s := range other.Descriptor.Settings {
			seen[s.Variable] = id
		}
	}
	for _, s := range d.Settings {
		switch id, taken := seen[s.Variable]; {
		case taken:
			return fmt.Errorf("%s is already a setting of %s", s.Variable, id)
		case !variableRE.MatchString(s.Variable) || strings.HasSuffix(s.Variable, fileSuffix):
			return fmt.Errorf("%q can't be the name of a variable", s.Variable)
		case s.Help == "":
			return fmt.Errorf("%s needs a help text", s.Variable)
		case s.Required && s.Alternative:
			return fmt.Errorf("%s can't be both required and an alternative", s.Variable)
		case s.Default != "" && (s.Secret || s.Required || s.Alternative):
			return fmt.Errorf("%s can't have a default", s.Variable)
		}
		seen[s.Variable] = d.ID
	}
	return nil
}

// All returns the providers, sorted by id.
func All() []Provider {
	mu.Lock()
	defer mu.Unlock()
	all := make([]Provider, 0, len(providers))
	for _, p := range providers {
		all = append(all, p)
	}
	slices.SortFunc(all, func(a, b Provider) int { return cmp.Compare(a.Descriptor.ID, b.Descriptor.ID) })
	return all
}
