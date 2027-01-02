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

package apply

import (
	"context"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sartorproj/sartor/internal/agentlink"
)

// Discovery says what the API of the cluster has. Everybody who is signed in to a cluster may ask
// for it.
type Discovery interface {
	ServerResourcesForGroupVersionWithContext(ctx context.Context, groupVersion string) (*metav1.APIResourceList, error)
}

// Support is what the API of a cluster has for a change of pods without their workload.
type Support struct {
	// Resize is true when running pods can get other values.
	Resize bool
	// NewPods is true when an admission policy can give values to new pods.
	NewPods bool
}

// Discover asks the API what it has. Versions say little about that, because both can be turned off
// and a distribution can have its own.
func Discover(ctx context.Context, d Discovery) (s Support, err error) {
	has := func(groupVersion, name string) (bool, error) {
		list, err := d.ServerResourcesForGroupVersionWithContext(ctx, groupVersion)
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == name }), nil
	}
	if s.Resize, err = has("v1", "pods/resize"); err != nil {
		return Support{}, err
	}
	if s.NewPods, err = has("admissionregistration.k8s.io/v1", "mutatingadmissionpolicies"); err != nil {
		return Support{}, err
	}
	return s, nil
}

// Capabilities tells a server about s.
func (s Support) Capabilities() []string {
	switch {
	case !s.Resize:
		return []string{agentlink.CapabilityNoResize}
	case s.NewPods:
		return []string{agentlink.CapabilityResize, agentlink.CapabilityNewPods}
	}
	return []string{agentlink.CapabilityResize}
}
