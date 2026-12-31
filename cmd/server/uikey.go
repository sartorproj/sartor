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
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
)

const (
	// uiKeyField is the field of the Secret with the key.
	uiKeyField = "api-key"
	// replacedKeysAnnotation has the ids of the keys that were in the Secret before and
	// may still be in use, separated by commas.
	replacedKeysAnnotation = "sartorproj.io/replaced-api-keys"
	// uiKeyQuiet is how long nobody may have used an old key before it is revoked. With
	// several replicas of the UI, one can still have it when another uses the new one.
	uiKeyQuiet = time.Hour
	// uiKeyAttempts is how often a run begins again because another one changed the Secret.
	uiKeyAttempts = 10
)

// uiKeyActor is who makes the keys of the UI, which tells them from those that somebody made
// with "server keys create".
var uiKeyActor = actor.Actor{Kind: actor.System, Name: "server keys setup", Origin: actor.OriginCommand}

// uiKeyFlags are those of "server keys setup".
type uiKeyFlags struct {
	secret      secretName
	renewBefore time.Duration
	timeout     time.Duration
	revoke      bool
}

func (f *uiKeyFlags) bind(fs *flag.FlagSet) {
	f.renewBefore = 30 * 24 * time.Hour
	fs.Var(&f.secret, "secret", "")
	fs.Func("renew-before", "", func(value string) (err error) {
		f.renewBefore, err = parseLifetime(value)
		return err
	})
	fs.BoolVar(&f.revoke, "revoke", false, "")
	fs.DurationVar(&f.timeout, "timeout", 5*time.Minute, "")
}

func (f *uiKeyFlags) run(
	ctx context.Context, url string, key apikey.Key, lifetime time.Duration, kube kubeClient, errOut io.Writer,
) error {
	switch {
	case f.revoke && f.secret.Name != "":
		return errors.New("--revoke is for all keys of this name, so it takes no --secret")
	case f.revoke:
		return f.revokeAll(ctx, url, key, errOut)
	case f.secret.Name == "":
		return errors.New("--secret is missing")
	case f.renewBefore <= 0 || f.renewBefore >= lifetime:
		return errors.New("--renew-before must be more than 0 and less than --expires-in")
	case url == "":
		return errors.New(database.URLVariable + " is not set")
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
	k := &uiKey{
		client: c, keys: apikey.NewStore(db), secret: f.secret, key: key,
		lifetime: lifetime, renewBefore: f.renewBefore, out: errOut,
	}
	for range uiKeyAttempts {
		if err = k.update(ctx); !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return err
}

// revokeAll revokes the keys that this command made, whatever Secret they are or were in.
func (f *uiKeyFlags) revokeAll(ctx context.Context, url string, made apikey.Key, errOut io.Writer) error {
	if url == "" {
		return errors.New(database.URLVariable + " is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()
	db, err := openWhenReady(ctx, url, f.timeout, errOut)
	if err != nil {
		return err
	}
	defer db.Close()
	store := apikey.NewStore(db)
	keys, err := store.List(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for _, k := range keys {
		if k.CreatedBy != made.CreatedBy || k.Name != made.Name || k.RevokedAt != nil || !k.ExpiresAt.After(time.Now()) {
			continue
		}
		if err := store.Revoke(ctx, k.ID, made.CreatedBy); err != nil {
			failed = append(failed, fmt.Errorf("revoking the key %s: %w", k.ID, err))
			continue
		}
		_, _ = fmt.Fprintf(errOut, "Revoked the key %s.\n", k.ID)
	}
	return errors.Join(failed...)
}

// uiKey looks after the key in a Secret.
type uiKey struct {
	client                client.Client
	keys                  *apikey.Store
	secret                secretName
	key                   apikey.Key
	lifetime, renewBefore time.Duration
	out                   io.Writer
}

// update makes a key if the Secret has none that lasts long enough, and otherwise revokes
// the ones before it that nobody uses any more. The error is a conflict when another run
// was faster.
func (k *uiKey) update(ctx context.Context) error {
	found, err := getSecret(ctx, k.client, k.secret)
	if err != nil {
		return err
	}
	if found == nil {
		return k.replace(ctx, nil, nil)
	}
	value := strings.TrimSpace(string(found.Data[uiKeyField]))
	if value != "" && !apikey.Issued(value) {
		return fmt.Errorf("the field %s of the Secret %s has something that isn't an API key from the database, "+
			"so it stays as it is",
			uiKeyField, k.secret.String())
	}
	current, err := k.keys.Find(ctx, value)
	replaced := replacedKeys(found)
	switch {
	case current.ID != "" && current.Role != k.key.Role:
		return fmt.Errorf("the Secret %s has a key with the role %s, so it stays as it is. "+
			"Use another Secret for a key with the role %s", k.secret.String(), current.Role, k.key.Role)
	case current.Clusters != nil || current.Namespaces != nil: // The new one would be for more.
		return fmt.Errorf("the Secret %s has a key for only some clusters or namespaces, so it stays as it is",
			k.secret.String())
	case errors.Is(err, apikey.ErrUnknown), errors.Is(err, apikey.ErrExpired), errors.Is(err, apikey.ErrRevoked):
		return k.replace(ctx, found, replaced)
	case err != nil:
		return err
	case time.Until(current.ExpiresAt) <= k.renewBefore:
		return k.replace(ctx, found, append(replaced, current.ID))
	}
	k.say("The key %s in the Secret %s is valid until %s.",
		current.ID, k.secret.String(), current.ExpiresAt.UTC().Format(time.RFC3339))
	return k.revokeUnused(ctx, found, current, replaced)
}

// replace writes a new key to the Secret. The key is saved first, so that the Secret never
// has one that doesn't work.
func (k *uiKey) replace(ctx context.Context, found *corev1.Secret, replaced []string) error {
	value, created, err := k.keys.Create(ctx, k.key, k.lifetime)
	if err != nil {
		return err
	}
	changed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: k.secret.Namespace, Name: k.secret.Name},
		Type:       corev1.SecretTypeOpaque,
	}
	if found != nil {
		changed = found.DeepCopy()
	}
	if changed.Data == nil {
		changed.Data = map[string][]byte{}
	}
	changed.Data[uiKeyField] = []byte(value)
	setReplacedKeys(changed, replaced)
	if found == nil {
		err = k.client.Create(ctx, changed)
	} else {
		err = k.client.Update(ctx, changed)
	}
	if err != nil {
		if arrived, cleanErr := k.revokeUnlessWritten(ctx, value, created.ID); !arrived {
			return errors.Join(fmt.Errorf("writing the Secret %s: %w", k.secret.String(), err), cleanErr)
		}
	}
	k.say("Wrote the new key %s to the Secret %s. It has the role %s and is valid until %s.",
		created.ID, k.secret.String(), created.Role, created.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

// revokeUnlessWritten is for a new key after an error, which can also mean that only the
// answer was lost. Nobody has the key if it isn't in the Secret.
func (k *uiKey) revokeUnlessWritten(ctx context.Context, value, id string) (written bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandTimeout)
	defer cancel()
	found, err := getSecret(ctx, k.client, k.secret)
	if err != nil {
		return false, fmt.Errorf("the new key %s may be in the Secret, so it wasn't revoked: %w", id, err)
	}
	if found != nil && string(found.Data[uiKeyField]) == value {
		return true, nil
	}
	if err := k.keys.Revoke(ctx, id, k.key.CreatedBy); err != nil {
		return false, fmt.Errorf("the new key %s, which nobody has, could not be revoked: %w", id, err)
	}
	return false, nil
}

// revokeUnused revokes the keys that were replaced, once the current one is in use and they
// aren't.
func (k *uiKey) revokeUnused(ctx context.Context, found *corev1.Secret, current apikey.Key, replaced []string) error {
	var left []string
	for _, id := range replaced {
		old, err := k.keys.Get(ctx, id)
		switch {
		case errors.Is(err, apikey.ErrUnknown), errors.Is(err, apikey.ErrExpired), errors.Is(err, apikey.ErrRevoked):
			continue
		case err != nil:
			return err
		case current.LastUsedAt == nil || !quiet(&current.CreatedAt) || !quiet(old.LastUsedAt):
			left = append(left, id)
			k.say("The key %s before it is still valid, until %s: it is revoked when the new one is used and it wasn't for %s.",
				id, old.ExpiresAt.UTC().Format(time.RFC3339), uiKeyQuiet)
			continue
		}
		if err := k.keys.Revoke(ctx, id, k.key.CreatedBy); err != nil {
			return fmt.Errorf("revoking the key %s before it: %w", id, err)
		}
		k.say("Revoked the key %s before it.", id)
	}
	if slices.Equal(left, replaced) {
		return nil
	}
	changed := found.DeepCopy()
	setReplacedKeys(changed, left)
	if err := k.client.Update(ctx, changed); err != nil {
		return fmt.Errorf("writing the Secret %s: %w", k.secret.String(), err)
	}
	return nil
}

func (k *uiKey) say(format string, args ...any) { _, _ = fmt.Fprintf(k.out, format+"\n", args...) }

// quiet tells whether t was long enough ago, or never.
func quiet(t *time.Time) bool { return t == nil || time.Since(*t) >= uiKeyQuiet }

func replacedKeys(secret *corev1.Secret) []string {
	ids := strings.Split(secret.Annotations[replacedKeysAnnotation], ",")
	return slices.DeleteFunc(ids, func(id string) bool { return id == "" })
}

func setReplacedKeys(secret *corev1.Secret, ids []string) {
	if len(ids) == 0 {
		delete(secret.Annotations, replacedKeysAnnotation)
		return
	}
	if secret.Annotations == nil {
		secret.Annotations = map[string]string{}
	}
	secret.Annotations[replacedKeysAnnotation] = strings.Join(ids, ",")
}
