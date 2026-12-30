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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/analysis"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/argocd"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/metrics/factory"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// ConditionTypeMetricsSourceConnected indicates connectivity of the
	// metrics backend, whichever it is.
	ConditionTypeMetricsSourceConnected = "MetricsSourceConnected"
	// ConditionTypePrometheusConnected indicates Prometheus connectivity. Only
	// set when Prometheus is the metrics backend.
	ConditionTypePrometheusConnected = "PrometheusConnected"
	// ConditionTypeGitProviderConnected indicates Git provider connectivity.
	ConditionTypeGitProviderConnected = "GitProviderConnected"
	// ConditionTypeArgoCDConnected indicates ArgoCD connectivity.
	ConditionTypeArgoCDConnected = "ArgoCDConnected"
	// ConditionTypeSecretRefsValid indicates all secretRefs point to Secrets
	// the controller is allowed to read.
	ConditionTypeSecretRefsValid = "SecretRefsValid"
	// ConditionTypeDurationsValid is False when a duration in the spec can't be
	// read, and absent otherwise.
	ConditionTypeDurationsValid = "DurationsValid"
	// ReasonInvalidDuration is the reason of that condition.
	ReasonInvalidDuration = "InvalidDuration"
	// ReasonConnected is the reason of a connection that needs no attention.
	ReasonConnected = "Connected"
	// ReasonTokenExpiresSoon is the reason of a working Git connection whose
	// token has to be replaced soon.
	ReasonTokenExpiresSoon = "TokenExpiresSoon"

	// tokenExpiryNotice is how long before its expiry a token is reported.
	tokenExpiryNotice = 14 * 24 * time.Hour

	// ConnectivityCheckInterval is the interval between connectivity checks.
	ConnectivityCheckInterval = 5 * time.Minute
)

// AtelierReconciler reconciles an Atelier object.
type AtelierReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// ControllerNamespace is the only namespace credential Secrets are read from.
	ControllerNamespace string
	// EnableGitWriteBack enables the Git provider connectivity check. When false
	// the controller never contacts the Git provider.
	EnableGitWriteBack bool
	// NewGitProvider creates the Git provider; defaults to DefaultGitProviderFactory.
	NewGitProvider engine.GitProviderFactory

	// TargetKinds are the kinds whose state is reported in the status; nil
	// reports none.
	TargetKinds *targetkind.Registry
	// APIReader reads them without the cache; defaults to the client.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=ateliers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=ateliers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=ateliers/finalizers,verbs=update
// +kubebuilder:rbac:groups=autoscaling.sartorproj.io,resources=tailorings,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list;watch;update;patch

// Reconcile implements the reconciliation loop for Atelier resources.
func (r *AtelierReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the Atelier instance
	atelier := &autoscalingv1alpha1.Atelier{}
	if err := r.Get(ctx, req.NamespacedName, atelier); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	logger.Info("Reconciling Atelier", "name", atelier.Name)

	if err := validateSecretRefs(atelier, r.ControllerNamespace); err != nil {
		logger.Error(err, "Atelier references a Secret outside the controller namespace")
		r.setCondition(atelier, ConditionTypeSecretRefsValid, metav1.ConditionFalse, engine.ReasonSecretNamespaceNotAllowed, err.Error())
	} else {
		r.setCondition(atelier, ConditionTypeSecretRefsValid, metav1.ConditionTrue, "Valid", "All secretRefs are in the controller namespace")
	}

	if invalid := unreadableDurations(atelier); invalid != "" {
		r.setCondition(atelier, ConditionTypeDurationsValid, metav1.ConditionFalse, ReasonInvalidDuration, invalid)
	} else {
		meta.RemoveStatusCondition(&atelier.Status.Conditions, ConditionTypeDurationsValid)
	}

	metricsConnected := r.updateMetricsSourceStatus(atelier, r.checkMetricsSourceConnection(ctx, atelier))

	// Check Git provider connectivity
	if r.EnableGitWriteBack {
		connection, err := r.checkGitProviderConnection(ctx, atelier)
		r.updateGitProviderStatus(atelier, connection, err)
	}

	// Check ArgoCD connectivity if enabled
	if atelier.Spec.ArgoCD != nil && atelier.Spec.ArgoCD.Enabled {
		argoCDConnected := r.checkArgoCDConnection(ctx, atelier)
		atelier.Status.ArgoCDConnected = argoCDConnected
		atelier.Status.LastArgoCDCheck = &metav1.Time{Time: time.Now()}

		if argoCDConnected {
			r.setCondition(atelier, ConditionTypeArgoCDConnected, metav1.ConditionTrue, ReasonConnected, "ArgoCD connection successful")
		} else {
			r.setCondition(atelier, ConditionTypeArgoCDConnected, metav1.ConditionFalse, "ConnectionFailed", "Failed to connect to ArgoCD")
		}
	}

	r.updateTargetKinds(ctx, atelier)
	r.updateOpenCostStatus(ctx, atelier)
	r.updatePricingStatus(atelier)

	// Count managed Tailorings
	tailoringList := &autoscalingv1alpha1.TailoringList{}
	if err := r.List(ctx, tailoringList); err != nil {
		logger.Error(err, "Failed to list Tailorings")
	} else {
		atelier.Status.ManagedTailorings = int32(len(tailoringList.Items))
	}

	// Update status
	if err := r.Status().Update(ctx, atelier); err != nil {
		logger.Error(err, "Failed to update Atelier status")
		return ctrl.Result{}, err
	}

	logger.Info("Atelier reconciled",
		"metricsSource", atelier.Status.MetricsSourceType,
		"metricsSourceConnected", metricsConnected,
		"gitConnected", atelier.Status.GitProviderConnected,
		"argoCDConnected", atelier.Status.ArgoCDConnected,
		"managedTailorings", atelier.Status.ManagedTailorings)

	return ctrl.Result{RequeueAfter: ConnectivityCheckInterval}, nil
}

// unreadableDurations names the settings with a duration that can't be read
// and what is used instead; empty when there are none.
func unreadableDurations(atelier *autoscalingv1alpha1.Atelier) string {
	var invalid []string
	check := func(name string, value *autoscalingv1alpha1.Duration, used time.Duration) {
		if value == nil {
			return
		}
		if _, err := value.Parse(); err != nil {
			invalid = append(invalid, fmt.Sprintf("%s %q is not a valid duration, so %dh is used instead.", name, string(*value), int(used.Hours())))
		}
	}
	check("spec.defaultAnalysisWindow", atelier.Spec.DefaultAnalysisWindow, analysis.DefaultWindow)
	if atelier.Spec.PRSettings != nil {
		check("spec.prSettings.cooldownPeriod", atelier.Spec.PRSettings.CooldownPeriod, engine.DefaultCooldown)
	}
	return strings.Join(invalid, " ")
}

// validateSecretRefs checks that every secretRef in the Atelier can be read
// under the controller-namespace restriction.
func validateSecretRefs(atelier *autoscalingv1alpha1.Atelier, controllerNamespace string) error {
	refs := []*corev1.SecretReference{factory.SecretRef(atelier), &atelier.Spec.GitProvider.SecretRef}
	if atelier.Spec.ArgoCD != nil {
		refs = append(refs, atelier.Spec.ArgoCD.SecretRef)
	}
	var errs []error
	for _, ref := range refs {
		if ref == nil || ref.Name == "" {
			continue
		}
		if _, err := secretref.Key(controllerNamespace, *ref); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// updateMetricsSourceStatus records the result of the metrics backend's
// connectivity check and reports whether it succeeded. PrometheusConnected
// and its status fields are only kept while Prometheus is the backend.
func (r *AtelierReconciler) updateMetricsSourceStatus(atelier *autoscalingv1alpha1.Atelier, err error) bool {
	name := factory.DisplayName(atelier)
	status, reason, message := metav1.ConditionTrue, ReasonConnected, name+" connection successful"
	switch {
	case err == nil:
	case secretref.IsNamespaceError(err):
		status, reason, message = metav1.ConditionFalse, engine.ReasonSecretNamespaceNotAllowed, err.Error()
	default:
		status, reason, message = metav1.ConditionFalse, "ConnectionFailed", fmt.Sprintf("Failed to connect to %s: %v", name, err)
	}

	now := &metav1.Time{Time: time.Now()}
	st := &atelier.Status
	st.MetricsSourceType, st.MetricsSourceConnected, st.LastMetricsSourceCheck = atelier.Spec.MetricsSourceType(), err == nil, now
	r.setCondition(atelier, ConditionTypeMetricsSourceConnected, status, reason, message)

	if st.MetricsSourceType == autoscalingv1alpha1.MetricsSourcePrometheus {
		st.PrometheusConnected, st.LastPrometheusCheck = err == nil, now
		r.setCondition(atelier, ConditionTypePrometheusConnected, status, reason, message)
	} else {
		st.PrometheusConnected, st.LastPrometheusCheck = false, nil
		meta.RemoveStatusCondition(&st.Conditions, ConditionTypePrometheusConnected)
	}
	return err == nil
}

// checkMetricsSourceConnection tests the connection to the metrics backend. It
// returns nil when the backend answers queries.
func (r *AtelierReconciler) checkMetricsSourceConnection(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) error {
	logger := log.FromContext(ctx)

	source, err := factory.New(ctx, r.Client, atelier, r.ControllerNamespace, factory.Options{})
	if err != nil {
		logger.Error(err, "Failed to create metrics client")
		return err
	}

	if err := source.CheckConnection(ctx); err != nil {
		logger.Error(err, "Metrics source connection check failed")
		return err
	}

	return nil
}

// updateGitProviderStatus records the result of the Git provider's
// connectivity check.
func (r *AtelierReconciler) updateGitProviderStatus(atelier *autoscalingv1alpha1.Atelier, connection provider.Connection, err error) {
	now := time.Now()
	atelier.Status.GitProviderConnected = err == nil
	atelier.Status.LastGitProviderCheck = &metav1.Time{Time: now}

	status, reason, message := metav1.ConditionTrue, ReasonConnected, "Git provider connection successful"
	switch expiry := connection.TokenExpiresAt; {
	case secretref.IsNamespaceError(err):
		status, reason, message = metav1.ConditionFalse, engine.ReasonSecretNamespaceNotAllowed, err.Error()
	case err != nil:
		status, reason = metav1.ConditionFalse, "ConnectionFailed"
		message = shorten(redact.Text(fmt.Sprintf("Failed to connect to Git provider: %v", err)))
	case expiry != nil && expiry.Before(now.Add(tokenExpiryNotice)):
		reason, message = ReasonTokenExpiresSoon, fmt.Sprintf(
			"Git provider connection successful, but the token expires on %s: replace it in the Secret before then", expiry.UTC().Format(time.DateOnly))
	}
	r.setCondition(atelier, ConditionTypeGitProviderConnected, status, reason, message)
}

// shorten limits a message that repeats the answer of a server. The API server
// rejects the whole status when a condition is longer than 32 KiB.
func shorten(message string) string {
	const limit = 2000
	if r := []rune(message); len(r) > limit {
		return string(r[:limit]) + "..."
	}
	return message
}

// checkGitProviderConnection tests the Git provider connection.
func (r *AtelierReconciler) checkGitProviderConnection(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (provider.Connection, error) {
	logger := log.FromContext(ctx)

	gitProvider, err := engine.NewGitProvider(ctx, r.Client, atelier, r.ControllerNamespace, r.NewGitProvider)
	if err != nil {
		logger.Error(err, "Failed to create Git provider")
		return provider.Connection{}, err
	}

	connection, err := gitProvider.CheckConnection(ctx)
	if err != nil {
		logger.Error(err, "Git provider connection check failed")
	}
	return connection, err
}

// checkArgoCDConnection tests the ArgoCD connection.
func (r *AtelierReconciler) checkArgoCDConnection(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) bool {
	logger := log.FromContext(ctx)

	cfg := argocd.Config{
		InsecureSkipVerify: atelier.Spec.ArgoCD.InsecureSkipVerify,
	}

	// If server URL is configured, get the token
	if atelier.Spec.ArgoCD.ServerURL != "" {
		cfg.ServerURL = atelier.Spec.ArgoCD.ServerURL

		if atelier.Spec.ArgoCD.SecretRef != nil {
			secret, err := secretref.Get(ctx, r.Client, r.ControllerNamespace, *atelier.Spec.ArgoCD.SecretRef)
			if err != nil {
				logger.Error(err, "Failed to get ArgoCD secret")
				return false
			}

			if token, ok := secret.Data["token"]; ok {
				cfg.Token = string(token)
			} else {
				logger.Error(fmt.Errorf("missing token"), "ArgoCD secret missing 'token' key")
				return false
			}
		}
	}

	argoClient := argocd.NewClient(cfg, r.Client)

	// Try to list applications to verify connectivity
	apps, err := argoClient.ListApplications(ctx)
	if err != nil {
		logger.Error(err, "ArgoCD connection check failed")
		return false
	}

	logger.Info("ArgoCD connection successful", "applicationCount", len(apps))
	return true
}

// setCondition sets a condition on the Atelier status.
func (r *AtelierReconciler) setCondition(atelier *autoscalingv1alpha1.Atelier, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: atelier.Generation,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&atelier.Status.Conditions, condition)
}

// SetupWithManager sets up the controller with the Manager.
func (r *AtelierReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Status writes (connectivity timestamps) must not retrigger the
	// reconcile; the periodic requeue drives the connectivity checks.
	return ctrl.NewControllerManagedBy(mgr).
		For(&autoscalingv1alpha1.Atelier{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("atelier").
		Complete(r)
}
