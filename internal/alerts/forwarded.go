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

package alerts

import (
	"context"
	"slices"

	"github.com/sartorproj/sartor/internal/integration"
)

// own tells whether a signal is an alert that a Sartor sent to the service, so that it isn't news.
// It would be there twice, and could go around in circles. Everything from a service has to come
// past this, however it got here.
func own(s integration.Signal) bool {
	return s.Type == integration.AlertSignal && integration.WasForwarded(s.Key)
}

func withoutOwn(signals []integration.Signal) []integration.Signal {
	return slices.DeleteFunc(slices.Clone(signals), own)
}

// withoutForwarded leaves out the alerts that Sartor sent to the service itself. An alert that the
// service doesn't show to everybody can be one of them, and nobody can tell. So while alerts are
// sent there, no new ones of that kind are taken.
func (u *update) withoutForwarded(ctx context.Context, list []placed) ([]placed, error) {
	var out []placed
	for _, s := range list {
		if own(s.Signal) {
			continue
		}
		if s.Type == integration.AlertSignal && s.Restricted && u.forwardsTo(u.receiver) {
			known := false
			if err := u.tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM alert_signals s JOIN alerts a ON a.id = s.alert_id
				WHERE a.receiver = $1 AND s.fingerprint = $2)`, u.receiver, s.Fingerprint).Scan(&known); err != nil {
				return nil, err
			}
			if !known {
				continue
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// forwardsTo tells whether alerts are sent to the service that a receiver gets its own from.
func (a *Alerts) forwardsTo(receiver string) bool {
	for _, f := range integration.Each[integration.Forwarder](a.Integrations) {
		if f.Rules().Receiver == receiver {
			return true
		}
	}
	return false
}

// link notes which alert an incident was opened for, if Sartor sent that alert to the service.
func (u *update) link(ctx context.Context, s integration.Signal) error {
	id := integration.ForwardedID(s.Key)
	if s.Type != integration.IncidentSignal || id == "" || s.Restricted {
		return nil
	}
	_, err := u.tx.Exec(ctx, `UPDATE incidents i SET alert_id = a.id FROM alerts a
		WHERE i.receiver = $1 AND i.external_id = $2 AND NOT i.restricted AND a.id = $3 AND i.alert_id IS DISTINCT FROM a.id`, u.receiver, s.Fingerprint, id)
	return err
}
