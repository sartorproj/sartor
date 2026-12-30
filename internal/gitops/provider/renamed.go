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
	"context"
	"strings"
)

// renames is implemented by providers whose repositories keep answering at a
// former path.
type renames interface {
	// IsFormerURL reports whether url is an address pr had before its
	// repository was renamed or moved.
	IsFormerURL(ctx context.Context, url string, pr *PullRequest) (bool, error)
}

// SamePullRequest reports whether url, which was recorded earlier, is an
// address of pr. Numbers are per repository, so they are not enough.
func SamePullRequest(ctx context.Context, p Provider, url string, pr *PullRequest) (bool, error) {
	if url == "" || strings.EqualFold(url, pr.URL) {
		return true, nil
	}
	if r, ok := p.(renames); ok {
		return r.IsFormerURL(ctx, url, pr)
	}
	return false, nil
}
