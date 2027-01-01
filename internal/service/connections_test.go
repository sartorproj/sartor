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

package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/controller"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func TestGitConnectionOf(t *testing.T) {
	const expires = "Git provider connection successful, but the token expires on 2030-01-02: replace it in the Secret before then"
	condition := func(status metav1.ConditionStatus, reason, message string, generation int64) *metav1.Condition {
		return &metav1.Condition{
			Type: engine.ConditionTypeGitProviderConnected, Status: status, Reason: reason, Message: message, ObservedGeneration: generation,
		}
	}
	long := strings.Repeat("the server is not available ", 1000)
	for name, tc := range map[string]struct {
		connected       bool
		condition       *metav1.Condition
		reason, message string
	}{
		"not checked yet":                 {},
		"connected, no condition":         {connected: true},
		"connected":                       {connected: true, condition: condition(metav1.ConditionTrue, engine.ReasonConnected, "Git provider connection successful", 2)},
		"token expires soon":              {true, condition(metav1.ConditionTrue, engine.ReasonTokenExpiresSoon, expires, 2), "TokenExpiresSoon", expires},
		"disconnected":                    {false, condition(metav1.ConditionFalse, "ConnectionFailed", "it failed", 2), "ConnectionFailed", "it failed"},
		"older controller":                {false, condition(metav1.ConditionFalse, "ConnectionFailed", "it failed", 0), "ConnectionFailed", "it failed"},
		"no message":                      {false, condition(metav1.ConditionFalse, "ConnectionFailed", "", 2), "ConnectionFailed", ""},
		"unknown":                         {false, condition(metav1.ConditionUnknown, "Checking", "not known", 2), "Checking", "not known"},
		"unknown reason":                  {false, condition(metav1.ConditionFalse, "SomethingNew", "new", 2), "SomethingNew", "new"},
		"unknown reason, connected":       {true, condition(metav1.ConditionTrue, "SomethingNew", "new", 2), "SomethingNew", "new"},
		"long":                            {false, condition(metav1.ConditionFalse, "ConnectionFailed", long, 2), "ConnectionFailed", long},
		"failed before the spec changed":  {condition: condition(metav1.ConditionFalse, "ConnectionFailed", "old", 1)},
		"expired before the spec changed": {connected: true, condition: condition(metav1.ConditionTrue, engine.ReasonTokenExpiresSoon, "old", 1)},
		"contradicts disconnected":        {condition: condition(metav1.ConditionTrue, engine.ReasonTokenExpiresSoon, "old", 2)},
		"contradicts connected":           {connected: true, condition: condition(metav1.ConditionFalse, "ConnectionFailed", "old", 2)},
		"unknown contradicts connected":   {connected: true, condition: condition(metav1.ConditionUnknown, "Checking", "old", 2)},
		// Older controllers wrote these.
		"credentials": {false, condition(metav1.ConditionFalse, "ConnectionFailed",
			"failed to connect to GitHub: GET https://user:secret@git.example.com/api/v3/user?token=secret: 401 Bad credentials []", 0),
			"ConnectionFailed", "failed to connect to GitHub: GET https://git.example.com/api/v3/user: 401 Bad credentials []"},
		"secret value": {false, condition(metav1.ConditionFalse, "ConnectionFailed", `invalid appId: strconv.ParseInt: parsing "secret": invalid syntax`, 0),
			"ConnectionFailed", "invalid appId"},
	} {
		for _, typ := range []autoscalingv1alpha1.GitProviderType{autoscalingv1alpha1.GitProviderGitHub, autoscalingv1alpha1.GitProviderGitLab} {
			t.Run(name+" on "+string(typ), func(t *testing.T) {
				atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default", Generation: 2}}
				atelier.Spec.GitProvider.Type = typ
				atelier.Status.GitProviderConnected = tc.connected
				// Another failed condition must not be taken for the one of Git.
				atelier.Status.Conditions = []metav1.Condition{{Type: engine.ConditionTypePrometheusConnected, Status: metav1.ConditionFalse, Reason: "Other", Message: "other"}}
				if tc.condition != nil {
					atelier.Status.Conditions = append(atelier.Status.Conditions, *tc.condition)
				}
				got := GitConnectionOf(atelier)
				assert.Equal(t, tc.connected, *got.Connected)
				assert.Equal(t, tc.reason, got.Reason)
				assert.Equal(t, tc.message, got.Message)
			})
		}
	}
}

// TestGitProviderCheckWithoutCredentials lets the controller check real
// providers and looks for credentials in the status, the log and the summary.
func TestGitProviderCheckWithoutCredentials(t *testing.T) {
	const secret = "hunter2"
	const token = secret + "-token-0123456789"
	server := func(handle http.HandlerFunc) string {
		srv := httptest.NewServer(handle)
		t.Cleanup(srv.Close)
		return strings.TrimPrefix(srv.URL, "http://")
	}
	// answers repeats the Authorization header, as a proxy might.
	answers := func(status int) string {
		return server(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"message": "refused: %s"}`, r.Header.Get("Authorization"))
		})
	}
	redirects := server(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+secret+":"+secret+"@127.0.0.1:1/login?token="+secret, http.StatusFound)
	})
	expiring := server(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"active": true, "scopes": ["api"], "expires_at": %q}`, time.Now().Add(72*time.Hour).UTC().Format(time.DateOnly))
	})
	const (
		closed   = "127.0.0.1:1"
		userInfo = "http://" + secret + "-user:" + secret + "@"
		gitHub   = autoscalingv1alpha1.GitProviderGitHub
		gitLab   = autoscalingv1alpha1.GitProviderGitLab
	)
	tokenOnly := map[string]string{"token": token}
	for name, tc := range map[string]struct {
		typ          autoscalingv1alpha1.GitProviderType
		baseURL      string
		secret       map[string]string
		reason, want string
	}{
		"github refuses":     {gitHub, userInfo + answers(401) + "?token=" + secret, tokenOnly, "ConnectionFailed", "401 refused: Bearer REDACTED"},
		"github unreachable": {gitHub, userInfo + closed, tokenOnly, "ConnectionFailed", `Get "http://127.0.0.1:1/api/v3/user": dial tcp`},
		"github redirects":   {gitHub, "http://" + redirects, tokenOnly, "ConnectionFailed", "redirects to http://127.0.0.1:1, which is not followed"},
		"github port":        {gitHub, "http://user:" + secret + "/@" + closed, tokenOnly, "ConnectionFailed", "invalid gitProvider.baseURL: expected"},
		"github slash":       {gitHub, "http://user:12/" + secret + "@" + closed, tokenOnly, "ConnectionFailed", "invalid gitProvider.baseURL: expected"},
		"github escape":      {gitHub, "http://user:%zz" + secret + "@" + closed, tokenOnly, "ConnectionFailed", "invalid gitProvider.baseURL: expected"},
		"github app ID":      {gitHub, "", map[string]string{"appId": secret}, "ConnectionFailed", "git provider secret sartor/git: invalid appId: expected a number"},
		"github key": {gitHub, "", map[string]string{"appId": "1", "installationId": "2", "privateKey": secret}, "ConnectionFailed",
			"private key is not PEM encoded"},
		"gitlab refuses":      {gitLab, "http://" + answers(401), tokenOnly, "ConnectionFailed", "the GitLab token is invalid, expired or revoked: refused: Bearer REDACTED"},
		"gitlab unreachable":  {gitLab, "http://" + closed, tokenOnly, "ConnectionFailed", "GitLab cannot be reached: Get"},
		"gitlab redirects":    {gitLab, "http://" + redirects, tokenOnly, "ConnectionFailed", "redirects to http://127.0.0.1:1, which is not followed"},
		"gitlab credentials":  {gitLab, userInfo + closed, tokenOnly, "ConnectionFailed", "invalid gitProvider.baseURL: expected"},
		"gitlab port":         {gitLab, "http://user:" + secret + "/@" + closed, tokenOnly, "ConnectionFailed", "invalid gitProvider.baseURL: expected"},
		"gitlab two words":    {gitLab, "", map[string]string{"token": token + " x"}, "ConnectionFailed", "the token must be a single word"},
		"gitlab certificate":  {gitLab, "", map[string]string{"token": token, "ca.crt": secret}, "ConnectionFailed", "ca.crt holds no PEM certificate"},
		"gitlab expires soon": {gitLab, "http://" + expiring, tokenOnly, "TokenExpiresSoon", "but the token expires on "},
	} {
		t.Run(name, func(t *testing.T) {
			atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default", Generation: 1}}
			atelier.Spec.Prometheus.URL = "http://" + closed
			atelier.Spec.GitProvider = autoscalingv1alpha1.GitProviderConfig{Type: tc.typ, BaseURL: tc.baseURL, SecretRef: corev1.SecretReference{Name: "git"}}
			credentials := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "git", Namespace: "sartor"}, Data: map[string][]byte{}}
			for k, v := range tc.secret {
				credentials.Data[k] = []byte(v)
			}
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(atelier, credentials).WithStatusSubresource(atelier).Build()

			var logs strings.Builder
			ctx := log.IntoContext(t.Context(), funcr.New(func(_, args string) { logs.WriteString(args + "\n") }, funcr.Options{}))
			r := &controller.AtelierReconciler{Client: c, Scheme: scheme, ControllerNamespace: "sartor", EnableGitWriteBack: true}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
			require.NoError(t, err)

			var checked autoscalingv1alpha1.Atelier
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "default"}, &checked))
			status, err := json.Marshal(checked.Status)
			require.NoError(t, err)
			reason, message := GitProviderNotice(&checked)
			assert.Equal(t, tc.reason, reason)
			assert.Contains(t, message, tc.want)
			for where, text := range map[string]string{"status": string(status), "log": logs.String(), "summary": message} {
				assert.NotContains(t, text, secret, where)
			}
		})
	}
}

func TestMetricsSourceSummaryOf(t *testing.T) {
	clickHouse := clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{URL: "http://clickhouse:8123", Preset: "otel"})
	switched := clickHouse.DeepCopy()
	clickHouse.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "clickhouse", MetricsSourceConnected: true}
	// Not checked yet since the switch from Prometheus.
	switched.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "prometheus", MetricsSourceConnected: true}
	// As written by a controller that does not know metricsSource.
	prometheus := &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus:9090"}},
		Status:     autoscalingv1alpha1.AtelierStatus{PrometheusConnected: true},
	}
	// A type that isn't known here has nothing to do with Prometheus.
	other := prometheus.DeepCopy()
	other.Spec.MetricsSource = &autoscalingv1alpha1.MetricsSourceConfig{Type: "other"}
	other.Status = autoscalingv1alpha1.AtelierStatus{MetricsSourceType: "other", MetricsSourceConnected: true}
	for name, tc := range map[string]struct {
		atelier *autoscalingv1alpha1.Atelier
		want    string
	}{
		"clickhouse": {clickHouse, `{"type":"clickhouse","url":"http://clickhouse:8123","connected":true,"preset":"otel"}`},
		"unchecked":  {switched, `{"type":"clickhouse","url":"http://clickhouse:8123","connected":false,"preset":"otel"}`},
		"other":      {other, `{"type":"other","url":"","connected":true}`},
		"prometheus": {prometheus, `{"type":"prometheus","url":"http://prometheus:9090","connected":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := json.Marshal(MetricsSourceSummaryOf(tc.atelier))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

// TestMetricsSourceSummaryOf_Message lets the controller check backends that
// fail and reads why.
func TestMetricsSourceSummaryOf_Message(t *testing.T) {
	const user, password = "secret-user", "secret-password"
	refuse := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	const closed = "127.0.0.1:1"
	denied := "Code: 516. DB::Exception: " + user + ": Authentication failed: password is incorrect, or there is no user with such name."
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "sartor"},
		Data:       map[string][]byte{"username": []byte(user), "password": []byte(password)},
	}
	prometheus := func(url string) *autoscalingv1alpha1.Atelier {
		return &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec:       autoscalingv1alpha1.AtelierSpec{Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: url}},
		}
	}
	clickHouse := func(url, secretNamespace string) *autoscalingv1alpha1.Atelier {
		return clickHouseAtelier(autoscalingv1alpha1.ClickHouseConfig{
			URL: url, SecretRef: &corev1.SecretReference{Name: "creds", Namespace: secretNamespace},
		})
	}
	for name, tc := range map[string]struct {
		atelier *autoscalingv1alpha1.Atelier
		want    string
	}{
		"prometheus": {
			prometheus("http://" + user + ":" + password + "@" + closed + "/prom?token=" + password),
			`Failed to connect to Prometheus: failed to connect to Prometheus: Post "http://127.0.0.1:1/prom/api/v1/query": dial tcp`,
		},
		"prometheus refuses": {prometheus(refuse(http.StatusUnauthorized, "no")), "client error: 401"},
		// Parts of the password end up in these errors of the parser.
		"prometheus escape": {prometheus("http://" + user + ":%zz" + password + "@" + closed), "Failed to connect to Prometheus: invalid Prometheus URL"},
		"prometheus port":   {prometheus("http://" + user + ":" + password + "/@" + closed), "Failed to connect to Prometheus: invalid Prometheus URL"},
		"clickhouse":        {clickHouse("http://"+closed+"/?password="+password, "sartor"), "Failed to connect to ClickHouse: "},
		"clickhouse refuses": {
			clickHouse(refuse(http.StatusForbidden, denied), "sartor"),
			"HTTP 403: Code: 516. DB::Exception: Authentication failed: password is incorrect",
		},
		"clickhouse port":        {clickHouse("http://"+user+":"+password+"/@"+closed, "sartor"), "Failed to connect to ClickHouse: invalid ClickHouse URL"},
		"clickhouse credentials": {clickHouse("http://"+user+":"+password+"@"+closed, "sartor"), "must not contain credentials; use secretRef"},
		"clickhouse secret":      {clickHouse("http://"+closed, "monitoring"), "monitoring"},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, autoscalingv1alpha1.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(tc.atelier, secret.DeepCopy()).WithStatusSubresource(tc.atelier).Build()
			r := &controller.AtelierReconciler{Client: c, Scheme: scheme, ControllerNamespace: "sartor"}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "default"}})
			require.NoError(t, err)

			var atelier autoscalingv1alpha1.Atelier
			require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "default"}, &atelier))
			got := MetricsSourceSummaryOf(&atelier)
			assert.False(t, *got.Connected)
			assert.Contains(t, got.Message, tc.want)
			assert.NotContains(t, got.Message, "secret-")
			assert.NotContains(t, got.Message, "zz")

			// Another backend was selected and not checked yet.
			atelier.Status.MetricsSourceType = "other"
			if tc.atelier.Spec.MetricsSource != nil {
				assert.Empty(t, MetricsSourceSummaryOf(&atelier).Message)
			}
		})
	}
}
