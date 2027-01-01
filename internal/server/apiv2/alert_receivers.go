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
package apiv2

import (
	"errors"
	"io"
	"net/http"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	maxDelivery = 1 << 20
	// readTimeout is how long a service has to send a delivery.
	readTimeout = 5 * time.Second
)

// receiveAlerts needs no API key, so it does as little as possible before it knows who
// is there. What it answers says nothing about the settings.
func (h *handler) receiveAlerts(w http.ResponseWriter, r *http.Request) {
	problem := h.receive(w, r)
	if problem == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if problem.Status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	// What wasn't read isn't worth waiting for.
	w.Header().Set("Connection", "close")
	auth.WriteProblem(w, *problem)
}

func (h *handler) receive(w http.ResponseWriter, r *http.Request) *auth.Problem {
	receiver := r.PathValue("receiver")
	if h.Alerts == nil {
		return asProblem(needsDatabase("Alerts"))
	}
	visit, err := h.Alerts.Begin(receiver, r.RemoteAddr, r.Header)
	if err != nil {
		if c, ok := h.Integrations.Get(receiver); ok && c.Err != nil {
			// It is right again soon, and until then nothing should get lost.
			return again("The settings of this receiver are wrong")
		}
		return refusal(r, err)
	}
	defer visit.End()
	if h.Database != nil && !h.Database.Ready() {
		return databaseAway
	}
	// Not every server under this can do that. Then its own limit counts.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(readTimeout))
	body, err := io.ReadAll(r.Body)
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		return &auth.Problem{Status: http.StatusRequestEntityTooLarge, Code: auth.CodeRequestTooLarge, Detail: "A delivery can have at most 1 MiB"}
	case err != nil:
		return again("The delivery didn't arrive in time")
	}
	if err := visit.Deliver(r.Context(), r.Header, body); err != nil {
		return refusal(r, err)
	}
	return nil
}

// again is for what the service has to send again. It isn't 429, after which
// Alertmanager gives up.
func again(detail string) *auth.Problem {
	return &auth.Problem{Status: http.StatusServiceUnavailable, Code: auth.CodeTimeout, Detail: detail}
}

func refusal(r *http.Request, err error) *auth.Problem {
	switch {
	case errors.Is(err, alerts.ErrUnknownReceiver):
		return notFound("There is no such receiver, or it isn't set up")
	case errors.Is(err, alerts.ErrRefused):
		return &auth.Problem{Status: http.StatusUnauthorized, Code: auth.CodeForbidden, Detail: "The delivery doesn't come from who it has to"}
	case errors.Is(err, alerts.ErrUnreadable):
		return invalid("The delivery isn't what this service sends")
	case errors.Is(err, alerts.ErrBusy):
		return again("There are too many deliveries at once")
	case errors.Is(err, database.ErrUnavailable):
		return databaseAway
	}
	log.FromContext(r.Context()).WithName("api").Error(err, "Could not save a delivery", "path", r.URL.Path)
	return again("The delivery could not be saved")
}
