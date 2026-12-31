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
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/server/api"
)

const defaultAPIKeySecretName = "sartor-api-keys"

// accessFlags say who can use the server, and whether through MCP.
type accessFlags struct {
	apiKeySecretName, apiKeySecretNamespace string
	enableMCP, mcpAllowWrites               bool
	// mcpAuth is deprecated. It is still accepted, so that servers started with
	// it keep starting.
	mcpAuth bool
}

func (f *accessFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.apiKeySecretName, "api-key-secret-name", defaultAPIKeySecretName,
		"Name of the Secret containing API keys. Every request needs one of them, unless the Secret is empty or, with the "+
			"default name, missing. Set it to \"\" to serve without authentication.")
	fs.StringVar(&f.apiKeySecretNamespace, "api-key-secret-namespace", "sartor-system", "Namespace of the API key Secret.")
	fs.BoolVar(&f.enableMCP, "enable-mcp", true, "Serve the read-only MCP server on "+mcpPath+". "+
		"It requires the API keys of the REST API when any are loaded.")
	fs.BoolVar(&f.mcpAuth, "mcp-auth", true,
		"Deprecated: has no effect. "+mcpPath+" always requires an API key when API keys are loaded.")
	fs.BoolVar(&f.mcpAllowWrites, "mcp-allow-writes", false,
		"Add the apply_recommendations MCP tool, which writes recommendations to Git. "+
			"Only takes effect with at least one API key loaded.")
}

// apiKeyTiming says when the API key Secret is read.
type apiKeyTiming struct {
	// startTimeout is how long the server tries to read the API keys, every
	// retry, before it gives up.
	startTimeout, retry time.Duration
	// reload is the time between checks for changed API keys.
	reload time.Duration
}

// The start timeout is shorter than usual liveness probes allow. Checking for
// changes only needs "get" on the Secret, which a watch would not.
var defaultAPIKeyTiming = apiKeyTiming{startTimeout: 30 * time.Second, retry: 2 * time.Second, reload: 30 * time.Second}

// errUnusableAPIKeys means that somebody configured API keys, but in a way that
// no request could ever use one.
var errUnusableAPIKeys = errors.New(`it has no usable API key: name the entries "api-key" or "key-..." and give them a value`)

// rejectAll are API keys that no request can match.
var rejectAll = map[string]bool{"": false}

// apiKeySecret is the Secret that holds the API keys.
type apiKeySecret struct {
	reader          client.Reader
	namespace, name string
}

// load returns the API keys. It returns none only when it is certain that none
// are configured: the name is empty, the Secret is empty, or the Secret with the
// default name does not exist. Everything else is an error, because serving
// without authentication would then expose an API that somebody meant to
// protect.
func (s apiKeySecret) load(ctx context.Context) (map[string]bool, error) {
	if s.name == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	secret := &corev1.Secret{}
	err := s.reader.Get(ctx, types.NamespacedName{Namespace: s.namespace, Name: s.name}, secret)
	// A 404 that does not come from the Kubernetes API, but for example from a
	// proxy, says nothing about the Secret.
	missing := apierrors.IsNotFound(err) && !apierrors.HasStatusCause(err, metav1.CauseTypeUnexpectedServerResponse)
	switch {
	case missing && s.name == defaultAPIKeySecretName:
		return nil, nil
	case missing:
		return nil, s.errorf("%w; create it, or set --api-key-secret-name= to serve without authentication", err)
	case apierrors.IsForbidden(err):
		return nil, s.errorf(`%w; grant "get" on it, or set --api-key-secret-name= to serve without authentication`, err)
	case err != nil:
		return nil, s.errorf("%w", err)
	case len(secret.Data) == 0:
		return nil, nil
	}

	keys := make(map[string]bool)
	for entry, value := range secret.Data {
		if strings.HasPrefix(entry, "key-") || entry == "api-key" {
			// HTTP headers can't carry the newline that files often end with.
			if key := strings.TrimSpace(string(value)); key != "" {
				keys[key] = true
			}
		}
	}
	if len(keys) == 0 {
		return nil, s.errorf("%w", errUnusableAPIKeys)
	}
	return keys, nil
}

func (s apiKeySecret) errorf(format string, err error) error {
	return fmt.Errorf("API key Secret %s/%s: "+format, s.namespace, s.name, err)
}

// loadAtStart is load, tried again until timeout.
func (s apiKeySecret) loadAtStart(ctx context.Context, timeout, period time.Duration, log logr.Logger) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		keys, err := s.load(ctx)
		if err == nil {
			return keys, nil
		}
		if last != nil && ctx.Err() != nil {
			return nil, last // err only says that the time is over
		}
		last = err
		log.Info("Could not load the API keys, trying again", "error", err.Error())
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(period):
		}
	}
}

// watch calls apply with the new API keys whenever they change, until ctx ends.
// A server that requires a key never stops doing so while it runs: when the
// Secret is gone, empty or can't be read, the last keys stay valid.
func (s apiKeySecret) watch(
	ctx context.Context, keys map[string]bool, period time.Duration, log logr.Logger, apply func(map[string]bool),
) {
	var problem string
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(period):
		}
		loaded, err := s.load(ctx)
		last := problem
		problem = ""
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, errUnusableAPIKeys) && len(keys) == 0:
			// Somebody turns authentication on, but without a key that works.
			loaded = rejectAll
			log.Error(err, "Every request is rejected until the Secret has a usable API key")
		case err != nil:
			if problem = err.Error(); problem != last {
				log.Error(err, "Could not check for changed API keys; authentication stays as it is")
			}
			continue
		case len(loaded) == 0 && len(keys) > 0:
			if problem = "none"; problem != last {
				log.Info("Warning: the API key Secret is gone or empty; the last API keys stay valid until the server restarts")
			}
			continue
		}
		if !maps.Equal(loaded, keys) {
			keys = loaded
			apply(keys)
		}
	}
}

// swapHandler is a handler that can be replaced while the server runs.
type swapHandler struct{ current atomic.Pointer[http.Handler] }

// start serves the routes of opts with the API keys of secret, and keeps doing so
// when they change, until ctx ends. When it fails, the handler must not be used.
func (s *swapHandler) start(
	ctx context.Context, secret apiKeySecret, timing apiKeyTiming,
	apiHandler *api.Handler, opts handlerOptions, mcpAuth bool, log logr.Logger,
) error {
	keys, err := secret.loadAtStart(ctx, timing.startTimeout, timing.retry, log)
	if err != nil {
		return err
	}
	use := func(keys map[string]bool) { s.use(apiHandler, opts, keys, mcpAuth, log) }
	use(keys)
	go secret.watch(ctx, keys, timing.reload, log, use)
	return nil
}

// use serves the routes of opts with these API keys from now on, and logs what
// that means. mcpAuth is the deprecated --mcp-auth.
func (s *swapHandler) use(
	apiHandler *api.Handler, opts handlerOptions, keys map[string]bool, mcpAuth bool, log logr.Logger,
) {
	inDatabase := opts.databaseKeys != nil
	switch {
	case opts.signIn != nil:
		log.Info("People can sign in. Every request needs a session, a personal token or an API key",
			"address", opts.signIn.PublicURL(), "secretKeys", len(keys))
	case len(keys) == 0 && opts.agents != nil:
		log.Info("The Secret has no API keys. Requests need one from the database: \"server keys create\" makes one")
	case len(keys) == 0 && inDatabase:
		log.Info("The Secret has no API keys. Requests need one as soon as there is one in the database; until then the API is unauthenticated!")
	case len(keys) == 0:
		log.Info("Warning: No API keys loaded. API will be unauthenticated!")
	case !maps.Equal(keys, rejectAll):
		log.Info("Loaded API keys", "count", len(keys))
	}
	if opts.enableMCP && len(keys) == 0 && inDatabase {
		log.Info("MCP server enabled; it needs an API key whenever the API does", "path", mcpPath)
	} else {
		logMCP(opts.enableMCP, mcpAuth, len(keys), log)
	}
	opts.apiKeys = keys
	if mcpWritesAllowed(opts.enableMCP, opts.mcpWrites != nil, len(keys) > 0 || inDatabase, log) {
		log.Info("MCP writes enabled: apply_recommendations is registered",
			"credentialsNamespace", opts.mcpWrites.ControllerNamespace, "workloadSource", opts.mcpWrites.WorkloadSource)
	} else {
		opts.mcpWrites = nil
	}
	h := newHandler(apiHandler, opts)
	s.current.Store(&h)
}

func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.current.Load()).ServeHTTP(w, r)
}
