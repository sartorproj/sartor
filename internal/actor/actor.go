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

// Package actor says who did something, for what is kept about it.
package actor

// Kind is what an actor is.
type Kind string

// APIKey is somebody with an API key, and System is Sartor itself or a person
// it can't tell the name of.
const (
	APIKey Kind = "apiKey"
	System Kind = "system"
)

// Actor is who did something, as it was at that time. It has no secrets.
type Actor struct {
	Kind Kind `json:"kind"`
	// ID stays the same when the name changes. It is empty for System.
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	// CredentialID is the id of the credential that was used.
	CredentialID string `json:"credentialId,omitempty"`
	// Origin is where the request came from, such as "command".
	Origin string `json:"origin,omitempty"`
}
