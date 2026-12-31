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
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/webhook"
)

const (
	secretsCommand = "secrets"

	passwordField      = "password"
	encryptionKeyField = "key"
)

const secretsUsage = `Create the Secrets that a new installation needs.

  server secrets create [--database-password NAMESPACE/NAME] [--encryption-key NAMESPACE/NAME]
                        [--database-volume NAMESPACE/NAME] [--agent-ca NAMESPACE/NAME] [--server NAMESPACE/NAME]

--database-password is a Secret with a random "` + passwordField + `" for a new database, and
--encryption-key one with a random "` + encryptionKeyField + `" for ` + webhook.KeyVariable + `. Only a Secret that is missing is created.

The others say what an earlier installation leaves behind: the PersistentVolumeClaim of the
database, the Secret with the certificate authority for agents, and the Deployment of the
server. If one of them exists, a missing Secret was lost. The command then fails and creates
nothing, because a new password or key doesn't fit the old data.
`

func runSecrets(ctx context.Context, args []string, kube kubeClient, errOut io.Writer) int {
	return exitCode(manageSecrets(ctx, args, kube, errOut), errOut)
}

func manageSecrets(ctx context.Context, args []string, kube kubeClient, errOut io.Writer) error {
	fs := newCommand(secretsCommand, secretsUsage, errOut)
	var password, key, volume, authority, server secretName
	fs.Var(&password, "database-password", "")
	fs.Var(&key, "encryption-key", "")
	fs.Var(&volume, "database-volume", "")
	fs.Var(&authority, "agent-ca", "")
	fs.Var(&server, "server", "")
	command, args := subcommand(args)
	if command != commandCreate {
		return noSuchCommand(fs, command)
	}
	if _, err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	if password.Name == "" && key.Name == "" {
		return errors.New("--database-password, --encryption-key or both are needed")
	}
	c, err := kube()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	earlierDatabase := trace{"the volume " + volume.String(), volume, &corev1.PersistentVolumeClaim{}, nil}
	wanted := []generatedSecret{
		{password, passwordField, "password of the database", "the database keeps the old password", rand.Text,
			[]trace{earlierDatabase}},
		{key, encryptionKeyField, "encryption key", "what was encrypted with the old key can't be read with a new one",
			newEncryptionKey, []trace{
				earlierDatabase,
				{"the Secret " + authority.String(), authority, &corev1.Secret{}, nil},
				{"the Deployment " + server.String(), server, &appsv1.Deployment{}, usesEncryptionKey},
			}},
	}
	// Everything is checked first, so that nothing is created when something was lost.
	var missing []generatedSecret
	for _, s := range wanted {
		if s.name.Name == "" {
			continue
		}
		exists, err := s.exists(ctx, c)
		if err != nil {
			return err
		}
		if exists {
			_, _ = fmt.Fprintf(errOut, "The Secret %s with the %s exists.\n", s.name.String(), s.what)
			continue
		}
		if err := s.checkNew(ctx, c); err != nil {
			return err
		}
		missing = append(missing, s)
	}
	for _, s := range missing {
		err := putSecret(ctx, c, s.name, nil, corev1.SecretTypeOpaque, map[string][]byte{s.field: []byte(s.value())})
		if apierrors.IsAlreadyExists(err) { // Another run was faster, and its value counts.
			if _, err = s.exists(ctx, c); err == nil {
				_, _ = fmt.Fprintf(errOut, "The Secret %s with the %s exists.\n", s.name.String(), s.what)
				continue
			}
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(errOut, "Created the Secret %s with a new %s.\n", s.name.String(), s.what)
	}
	return nil
}

// generatedSecret is a Secret with a random value.
type generatedSecret struct {
	name        secretName
	field, what string
	// lost is why a new value is no replacement for one that was lost.
	lost    string
	value   func() string
	earlier []trace
}

func (s *generatedSecret) exists(ctx context.Context, c client.Client) (bool, error) {
	found, err := getSecret(ctx, c, s.name)
	if err != nil || found == nil {
		return false, err
	}
	if len(found.Data[s.field]) == 0 {
		return false, fmt.Errorf("the Secret %s exists, but its field %s is missing or empty. Add the %s there, "+
			"or delete the Secret if it was never used", s.name.String(), s.field, s.what)
	}
	return true, nil
}

// checkNew fails if there was a value before.
func (s *generatedSecret) checkNew(ctx context.Context, c client.Client) error {
	for _, t := range s.earlier {
		exists, err := t.exists(ctx, c)
		if err != nil {
			return err
		}
		if exists {
			return fmt.Errorf("the Secret %s with the %s is gone, but %s is from an earlier installation, and %s. "+
				"Create the Secret again with the old value in the field %s", s.name.String(), s.what, t.what, s.lost, s.field)
		}
	}
	return nil
}

// trace is what an earlier installation leaves behind.
type trace struct {
	what   string
	name   secretName
	object client.Object
	// counts is nil if the object always does.
	counts func(client.Object) bool
}

func (t *trace) exists(ctx context.Context, c client.Client) (bool, error) {
	if t.name.Name == "" {
		return false, nil
	}
	object := t.object.DeepCopyObject().(client.Object)
	err := c.Get(ctx, client.ObjectKey(t.name), object)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking for %s: %w", t.what, err)
	}
	return t.counts == nil || t.counts(object), nil
}

// usesEncryptionKey is false for a server that never encrypted anything.
func usesEncryptionKey(object client.Object) bool {
	deployment, ok := object.(*appsv1.Deployment)
	return ok && slices.ContainsFunc(deployment.Spec.Template.Spec.Containers, func(c corev1.Container) bool {
		return slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == webhook.KeyVariable })
	})
}

func newEncryptionKey() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return base64.StdEncoding.EncodeToString(key)
}
