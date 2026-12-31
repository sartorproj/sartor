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

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/pki"
)

// kubeClient connects to the cluster, for the commands that need it.
type kubeClient func() (client.Client, error)

func newKubeClient() (client.Client, error) {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// secretName is a flag with the namespace and the name of a Secret.
type secretName types.NamespacedName

func (s *secretName) String() string {
	if s.Name == "" {
		return ""
	}
	return s.Namespace + "/" + s.Name
}

func (s *secretName) Set(value string) error {
	namespace, name, _ := strings.Cut(value, "/")
	if namespace == "" || name == "" || strings.Contains(name, "/") {
		return errors.New("it must look like NAMESPACE/NAME")
	}
	s.Namespace, s.Name = namespace, name
	return nil
}

type setupFlags struct {
	caDir   string
	secret  secretName
	timeout time.Duration
}

func (f *setupFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.caDir, "ca-dir", "", "")
	fs.Var(&f.secret, "token-secret", "")
	fs.DurationVar(&f.timeout, "timeout", 5*time.Minute, "")
}

func (f *setupFlags) run(
	ctx context.Context, url, name string, by actor.Actor, lifetime time.Duration, kube kubeClient, errOut io.Writer,
) error {
	switch {
	case f.caDir == "":
		return errors.New("--ca-dir is missing")
	case f.secret.Name == "":
		return errors.New("--token-secret is missing")
	case url == "":
		return errors.New(database.URLVariable + " is not set")
	}
	hash, err := pki.LoadPin(f.caDir)
	if err != nil {
		return fmt.Errorf("--ca-dir: %w", err)
	}
	c, err := kube()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	db, err := openWhenReady(ctx, url, f.timeout, errOut)
	if err != nil {
		return err
	}
	defer db.Close()
	secret := &agentSecret{client: c, name: f.secret, hash: hash}
	result, err := clusters.NewStore(db).Setup(ctx, name, by, lifetime, secret)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(errOut, map[clusters.SetupResult]string{
		clusters.SetupNewToken:   "Wrote a new bootstrap token for the cluster %s to the Secret %s.\n",
		clusters.SetupHasToken:   "The cluster %s already has a bootstrap token in the Secret %s.\n",
		clusters.SetupRegistered: "The cluster %s was registered before, so the Secret %s stays as it is.\n",
		clusters.SetupRevoked: "The bootstrap tokens of the cluster %s were revoked, so the Secret %s stays as it is. " +
			"Use \"server clusters token\" if its agent should register.\n",
	}[result], name, f.secret.String())
	return err
}

// openWhenReady waits for the database until ctx ends, which is after timeout.
func openWhenReady(ctx context.Context, url string, timeout time.Duration, errOut io.Writer) (*database.DB, error) {
	db, err := database.Open(url)
	if err != nil {
		return nil, err
	}
	log := funcr.New(func(_, args string) { _, _ = fmt.Fprintln(errOut, args) }, funcr.Options{})
	if err := db.Prepare(ctx, log); err != nil {
		db.Close()
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("the database was not ready within %s", timeout)
		}
		return nil, err
	}
	return db, nil
}

// The fields of the Secret for the agent.
const (
	tokenField = "token"
	hashField  = "ca-hash"
)

// agentSecret is the Secret from which an agent gets what it needs to register.
type agentSecret struct {
	client client.Client
	name   secretName
	hash   string

	found *corev1.Secret // nil if there is none
}

func (s *agentSecret) Token(ctx context.Context) (string, error) {
	found, err := getSecret(ctx, s.client, s.name)
	if err != nil || found == nil {
		return "", err
	}
	s.found = found
	return strings.TrimSpace(string(found.Data[tokenField])), nil
}

func (s *agentSecret) Store(ctx context.Context, token string) error {
	return putSecret(ctx, s.client, s.name, s.found, corev1.SecretTypeOpaque, map[string][]byte{
		tokenField: []byte(token), hashField: []byte(s.hash),
	})
}

// getSecret returns nil if there is no such Secret.
func getSecret(ctx context.Context, c client.Client, name secretName) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey(name), &secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the Secret %s: %w", name.String(), err)
	}
	return &secret, nil
}

// putSecret creates a Secret, or changes fields of the one that was found. It
// fails if somebody else was faster.
func putSecret(
	ctx context.Context, c client.Client, name secretName, found *corev1.Secret,
	kind corev1.SecretType, data map[string][]byte,
) error {
	var err error
	if found == nil {
		err = c.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: name.Namespace, Name: name.Name}, Type: kind, Data: data,
		})
	} else {
		changed := found.DeepCopy()
		if changed.Data == nil {
			changed.Data = map[string][]byte{}
		}
		same := true
		for field, value := range data {
			same = same && bytes.Equal(changed.Data[field], value)
			changed.Data[field] = value
		}
		if same {
			return nil
		}
		err = c.Update(ctx, changed)
	}
	if err != nil {
		return fmt.Errorf("writing the Secret %s: %w", name.String(), err)
	}
	return nil
}

// authorityInSecret returns the authority in a Secret. With create, it makes one
// if the Secret is missing or has neither a certificate nor a key.
func authorityInSecret(ctx context.Context, kube kubeClient, name secretName, create bool) (*pki.Authority, error) {
	c, err := kube()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	for {
		found, err := getSecret(ctx, c, name)
		if err != nil {
			return nil, err
		}
		empty := found == nil || len(found.Data[pki.CertificateFile])+len(found.Data[pki.KeyFile]) == 0
		if !empty {
			a, err := pki.ParseAuthority(found.Data[pki.CertificateFile], found.Data[pki.KeyFile], found.Data[pki.TrustedFile])
			if err != nil {
				return nil, fmt.Errorf("certificate authority in the Secret %s: %w", name.String(), err)
			}
			return a, nil
		}
		if !create {
			return nil, fmt.Errorf("the Secret %s has no certificate authority", name.String())
		}
		certificate, key, err := pki.NewAuthority()
		if err != nil {
			return nil, err
		}
		err = putSecret(ctx, c, name, found, corev1.SecretTypeTLS, map[string][]byte{
			pki.CertificateFile: certificate, pki.KeyFile: key,
		})
		// Another run was faster, and its authority counts.
		if err != nil && !apierrors.IsAlreadyExists(err) && !apierrors.IsConflict(err) {
			return nil, err
		}
	}
}
