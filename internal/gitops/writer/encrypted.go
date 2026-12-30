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

package writer

import (
	"errors"
	"regexp"

	"gopkg.in/yaml.v3"
)

// ErrEncrypted is returned for a file with values encrypted by SOPS.
var ErrEncrypted = errors.New("the file is encrypted with SOPS: a change would invalidate its checksum or its encrypted values; " +
	"move the resources to a file that is not encrypted")

// sopsValue matches a whole value written by SOPS. Its checksum is one too, so
// every file with SOPS metadata has at least one.
var sopsValue = regexp.MustCompile(`^ENC\[AES256_GCM,data:.*,iv:.+,tag:.+,type:\w+\]$`)

// checkNotEncrypted returns ErrEncrypted when SOPS encrypted any value below
// the nodes. The checksum covers the whole file, also the values and documents
// that are readable, so none of them can be changed without the key.
func checkNotEncrypted(nodes ...*yaml.Node) error {
	for _, n := range nodes {
		if n.Kind == yaml.ScalarNode && sopsValue.MatchString(n.Value) {
			return ErrEncrypted
		}
		if err := checkNotEncrypted(n.Content...); err != nil {
			return err
		}
	}
	return nil
}
