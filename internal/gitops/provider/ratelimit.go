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

package provider

import (
	"fmt"
	"time"
)

// RateLimitError reports that the provider refuses requests for now.
type RateLimitError struct {
	// ResetAt is when requests are accepted again; zero when the provider did not say.
	ResetAt time.Time
	// Err is the provider's own error.
	Err error
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("rate limit reached: %v", e.Err)
}

// Unwrap returns the provider's own error.
func (e *RateLimitError) Unwrap() error { return e.Err }
