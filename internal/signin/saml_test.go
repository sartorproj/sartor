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

package signin

import (
	"errors"
	"fmt"
	"testing"

	"github.com/crewjam/saml"
	"github.com/russellhaering/goxmldsig/etreeutils"
	"github.com/stretchr/testify/assert"
)

// TestAttack_SAMLReason has errors with text from an answer in them. The log and the audit log only get our own.
func TestAttack_SAMLReason(t *testing.T) {
	const sent = "written by whoever sent it"
	texts := map[string]bool{}
	for _, kind := range []error{
		errNotStored, saml.ErrAssertionReplayed, etreeutils.ErrTraversalLimit, saml.ErrUntrustedCertificate,
		saml.ErrCertificateNotValidNow, saml.ErrInvalidSignature, saml.ErrIssuerMismatch, saml.ErrDestinationMismatch,
		saml.ErrAudienceMismatch, saml.ErrRequestIDMismatch, saml.ErrNotYetValid, saml.ErrExpired, saml.ErrDecryptionFailed,
		saml.ErrUnsupported, saml.ErrMissingElement, saml.ErrMalformedMessage,
		saml.ErrBadStatus{Status: sent, SubStatus: sent, Message: sent},
	} {
		text := samlReason(&saml.InvalidResponseError{PrivateErr: fmt.Errorf("%s: %w", sent, kind), Response: sent}).Error()
		assert.NotContains(t, text, sent)
		assert.False(t, texts[text], "%s says the same as another one", text)
		texts[text] = true
	}
	assert.Equal(t, errUnreadable, samlReason(errors.New(sent)))
	assert.Equal(t, "the answer is signed with a certificate that isn't in the metadata of the identity provider",
		samlReason(errors.Join(saml.ErrInvalidSignature, saml.ErrUntrustedCertificate)).Error(), "the more exact one")
}
