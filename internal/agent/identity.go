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

package agent

import (
	"bytes"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/pki"
)

// identity is how the server knows this agent. A new process, also on another
// node, goes on with the one of the last.
type identity struct {
	// clusterUID is that of the cluster it was made in. A copy of the Secret in
	// another cluster is worthless.
	clusterUID string
	key        crypto.Signer
	// certificate is nil before the registration.
	certificate *x509.Certificate
	authorities []*x509.Certificate
	// nextKey is that of a certificate that was asked for. It is stored first, so
	// that an answer isn't lost when the agent stops.
	nextKey crypto.Signer
	// tokenID is the public part of the token that registered the agent.
	tokenID string
	// mark is what the server's database had last. See SetMark of the protocol.
	mark string
	// stored is the content of the Secret when it was last read or written.
	stored map[string][]byte
}

// errIdentityChanged means that another agent of the cluster has registered or
// renewed the certificate. That can happen when a process was frozen and doesn't
// know yet that it isn't the leader any more.
var errIdentityChanged = errors.New("another agent of this cluster has changed the stored certificate, reading it again")

// valid reports whether there is a certificate that hasn't expired.
func (i *identity) valid(now time.Time) bool {
	return i.certificate != nil && now.Before(i.certificate.NotAfter)
}

func (i *identity) tlsConfig() *tls.Config {
	return pki.AgentConfig(tls.Certificate{
		Certificate: [][]byte{i.certificate.Raw}, PrivateKey: i.key, Leaf: i.certificate,
	}, i.authorities)
}

func isFor(certificate *x509.Certificate, key crypto.Signer) bool {
	public, ok := key.Public().(interface{ Equal(crypto.PublicKey) bool })
	return ok && public.Equal(certificate.PublicKey)
}

// use replaces the certificate by one for nextKey.
func (i *identity) use(certificate *x509.Certificate) error {
	if !isFor(certificate, i.nextKey) {
		return errors.New("the certificate that the server sent is for another key")
	}
	i.key, i.nextKey, i.certificate = i.nextKey, nil, certificate
	return nil
}

// The fields of the Secret.
const (
	secretKey         = corev1.TLSPrivateKeyKey
	secretCertificate = corev1.TLSCertKey
	secretAuthorities = "ca.crt"
	secretNextKey     = "next.key"
	secretTokenID     = "token-id"
	secretClusterUID  = "cluster-uid"
	secretMark        = "database-mark"
)

// SecretStore keeps the identity in a Secret. Client must not have a cache, since
// that would need the permission to list all Secrets.
type SecretStore struct {
	Client client.Client
	Name   types.NamespacedName
}

func (s SecretStore) load(ctx context.Context) (*identity, error) {
	var secret corev1.Secret
	if err := s.Client.Get(ctx, s.Name, &secret); apierrors.IsNotFound(err) {
		return &identity{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("reading the Secret %s: %w", s.Name, err)
	}
	i := &identity{clusterUID: string(secret.Data[secretClusterUID]), tokenID: string(secret.Data[secretTokenID]), mark: string(secret.Data[secretMark]), stored: secret.Data}
	var errs []error
	read := func(field string, fn func([]byte) error) {
		if data := secret.Data[field]; len(data) > 0 {
			if err := fn(data); err != nil {
				errs = append(errs, fmt.Errorf("%s in the Secret %s: %w", field, s.Name, err))
			}
		}
	}
	read(secretKey, func(data []byte) (err error) { i.key, err = pki.DecodeKey(data); return err })
	read(secretNextKey, func(data []byte) (err error) { i.nextKey, err = pki.DecodeKey(data); return err })
	read(secretAuthorities, func(data []byte) (err error) { i.authorities, err = pki.DecodeCertificates(data); return err })
	read(secretCertificate, func(data []byte) error {
		list, err := pki.DecodeCertificates(data)
		if err == nil {
			i.certificate = list[0]
		}
		return err
	})
	switch {
	case i.certificate == nil:
	case i.key == nil || i.authorities == nil:
		errs = append(errs, fmt.Errorf("the Secret %s is incomplete", s.Name))
	case !isFor(i.certificate, i.key):
		errs = append(errs, fmt.Errorf("the key in the Secret %s is not that of the certificate", s.Name))
	}
	return i, errors.Join(errs...)
}

// save fails with errIdentityChanged instead of replacing what it doesn't know.
func (s SecretStore) save(ctx context.Context, i *identity) error {
	data := map[string][]byte{secretClusterUID: []byte(i.clusterUID), secretTokenID: []byte(i.tokenID)}
	if i.mark != "" {
		data[secretMark] = []byte(i.mark)
	}
	for field, key := range map[string]crypto.Signer{secretKey: i.key, secretNextKey: i.nextKey} {
		if key == nil {
			continue
		}
		encoded, err := pki.EncodeKey(key)
		if err != nil {
			return err
		}
		data[field] = encoded
	}
	if i.certificate != nil {
		data[secretCertificate] = pki.EncodeCertificates(i.certificate.Raw)
	}
	if len(i.authorities) > 0 {
		ders := make([][]byte, 0, len(i.authorities))
		for _, c := range i.authorities {
			ders = append(ders, c.Raw)
		}
		data[secretAuthorities] = pki.EncodeCertificates(ders...)
	}
	var secret corev1.Secret
	err := s.Client.Get(ctx, s.Name, &secret)
	switch {
	case apierrors.IsNotFound(err):
		secret = corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Name.Namespace, Name: s.Name.Name}, Data: data}
		err = s.Client.Create(ctx, &secret)
	case err == nil && !maps.EqualFunc(secret.Data, i.stored, bytes.Equal):
		return errIdentityChanged
	case err == nil:
		secret.Data = data
		err = s.Client.Update(ctx, &secret)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) {
		return errIdentityChanged
	}
	if err != nil {
		return fmt.Errorf("writing the Secret %s: %w", s.Name, err)
	}
	i.stored = data
	return nil
}
