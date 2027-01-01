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

package forward

import (
	"bytes"
	"context"
	"fmt"
	"net/http"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// smaller is the part of the limit that is tried when a service says that an alert is too large
// although it is within the limit.
const smaller = 8

// Post sends what render makes of an alert, with at most limit bytes.
func Post(
	ctx context.Context, client *safehttp.Client, address string, header http.Header, a integration.ForwardedAlert, limit int, render func(Parts) any,
) error {
	for {
		body, err := Fit(a, limit, render)
		if err != nil {
			return err
		}
		r, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
		if err != nil {
			return fmt.Errorf("%w: it has no such address", integration.ErrRejected)
		}
		r.Header = header.Clone()
		r.Header.Set("Content-Type", "application/json")
		answer, err := client.Do(r)
		if err == nil && answer.Status == http.StatusRequestEntityTooLarge && len(body) > limit/smaller {
			limit /= smaller
			continue
		}
		if err == nil && answer.Status == http.StatusPaymentRequired {
			return fmt.Errorf("%w with the status %d: the account can't take more alerts", integration.ErrUnauthorized, answer.Status)
		}
		return integration.Answered(answer, err)
	}
}
