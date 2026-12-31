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
	"net/http"

	"github.com/sartorproj/sartor/internal/server/auth"
)

// maxDelivery is the largest body of a request of a service that sends alerts.
const maxDelivery = 1 << 20

// receiveAlerts is receiveAlerts of the specification. Nobody has checked who sends the
// request: it comes without an API key, and auth.CallerOf is somebody who can only read.
// So the first thing to do with the body is to verify it.
func (h *handler) receiveAlerts(w http.ResponseWriter, _ *http.Request) {
	auth.WriteProblem(w, *notYet)
}
