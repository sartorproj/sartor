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

package agentlink

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/version"
)

const (
	cpuTrigger    = "cpu"
	memoryTrigger = "memory"
)

// ForecastTrigger is the name of the trigger in a ScaledObject that is Sartor's.
const ForecastTrigger = "sartor-forecast"

// FallsBackLate reports whether this KEDA waits for the failureThreshold of a fallback,
// and still scales on cpu and memory then. Before 2.17, it sets the workload to the pods
// of the fallback after a single failed read, however much load there is. An unknown
// version counts as an old one.
func FallsBackLate(keda string) bool {
	v, err := version.ParseGeneric(keda)
	return err == nil && v.AtLeast(version.MajorMinor(2, 17))
}

// FallsBackEarly reports whether this KEDA surely doesn't. It is false for an unknown one.
func FallsBackEarly(keda string) bool {
	_, err := version.ParseGeneric(keda)
	return err == nil && !FallsBackLate(keda)
}

// KindForecastAnswer is the kind of the objects with what KEDA gets for a ScaledObject.
// They have its name.
const KindForecastAnswer = "ForecastAnswer"

// ForecastAnswer is the content of such an object.
type ForecastAnswer struct {
	// Kind and Name are those of the workload.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Reason is one of package forecast.
	Reason string `json:"reason"`
	// LastReadAt is when KEDA last asked, since the agent runs.
	LastReadAt *time.Time `json:"lastReadAt,omitempty"`
	// Changed is what ScalingInputs returns now, if the forecast is for others.
	Changed string `json:"changed,omitempty"`
}

// ForecastAnswerKey returns the key of the answer for a ScaledObject.
func ForecastAnswerKey(namespace, scaledObject string) Key {
	return Key{Group: "autoscaling.sartorproj.io", Kind: KindForecastAnswer, Namespace: namespace, Name: scaledObject}
}

// forecastPath is before the namespace and the name of a ScaledObject.
const forecastPath = "/v1/"

// ForecastURL returns where KEDA reads the forecast for a ScaledObject from the agent
// at an address.
func ForecastURL(address, namespace, scaledObject string) string {
	return strings.TrimSuffix(address, "/") + forecastPath + namespace + "/" + scaledObject
}

// ForecastOf returns for which ScaledObject such a URL is.
func ForecastOf(url string) (namespace, scaledObject string, ok bool) {
	i := strings.LastIndex(url, forecastPath)
	if i < 0 {
		return "", "", false
	}
	namespace, scaledObject, ok = strings.Cut(url[i+len(forecastPath):], "/")
	return namespace, scaledObject, ok && namespace != "" && scaledObject != ""
}

// Scaled is what a ScaledObject says about its workload and Sartor's trigger.
type Scaled struct {
	Workload Key
	Min, Max int32
	// Reads is true when it has the trigger, and Fallback when it has a fallback.
	Reads, Fallback bool
	// FallbackReplicas is the number of pods of the fallback, nil without one.
	FallbackReplicas *int32
	// Only is true when all other triggers are for cpu or memory.
	Only bool
	// URL is the one of the trigger.
	URL string
}

// ScaledOf reads the content of a ScaledObject.
func ScaledOf(namespace string, content []byte) (Scaled, error) {
	var o struct {
		Spec struct {
			ScaleTargetRef struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Name       string `json:"name"`
			} `json:"scaleTargetRef"`
			MinReplicaCount *int32 `json:"minReplicaCount"`
			MaxReplicaCount *int32 `json:"maxReplicaCount"`
			Triggers        []struct {
				Type     string `json:"type"`
				Name     string `json:"name"`
				Metadata struct {
					URL string `json:"url"`
				} `json:"metadata"`
			} `json:"triggers"`
			Fallback *struct {
				Replicas int32 `json:"replicas"`
			} `json:"fallback"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(content, &o); err != nil {
		return Scaled{}, err
	}
	ref := o.Spec.ScaleTargetRef
	group, _, _ := strings.Cut(cmp.Or(ref.APIVersion, "apps/v1"), "/")
	out := Scaled{
		Workload: Key{Group: group, Kind: cmp.Or(ref.Kind, "Deployment"), Namespace: namespace, Name: ref.Name},
		Min:      1, Max: 100, Only: true, Fallback: o.Spec.Fallback != nil,
	}
	if o.Spec.Fallback != nil {
		out.FallbackReplicas = &o.Spec.Fallback.Replicas
	}
	if m := o.Spec.MinReplicaCount; m != nil {
		out.Min = *m
	}
	if m := o.Spec.MaxReplicaCount; m != nil {
		out.Max = *m
	}
	for _, t := range o.Spec.Triggers {
		switch {
		case t.Name == ForecastTrigger:
			out.Reads, out.URL = true, t.Metadata.URL
		case t.Type != cpuTrigger && t.Type != memoryTrigger:
			out.Only = false
		}
	}
	return out, nil
}

// ScalingInputs identifies what the usage per pod at the target of an autoscaler comes
// from: the cpu triggers of a ScaledObject and the cpu requests in its workload, both as
// the agent sends them. Another result means that a forecast has to be worked out again.
func ScalingInputs(scaledObject, workload []byte) (string, error) {
	var scaled struct {
		Spec struct {
			Triggers []struct {
				Type       string `json:"type"`
				MetricType string `json:"metricType"`
				Metadata   struct {
					Type          string `json:"type"`
					Value         string `json:"value"`
					ContainerName string `json:"containerName"`
				} `json:"metadata"`
			} `json:"triggers"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(scaledObject, &scaled); err != nil {
		return "", err
	}
	var object struct {
		Spec any `json:"spec"`
	}
	if err := json.Unmarshal(workload, &object); err != nil {
		return "", err
	}
	parts := []string{}
	for _, t := range scaled.Spec.Triggers {
		if t.Type == cpuTrigger {
			parts = append(parts, "trigger", t.MetricType, t.Metadata.Type, t.Metadata.Value, t.Metadata.ContainerName)
		}
	}
	parts = append(parts, cpuIn(object.Spec, "")...)
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16]), nil
}

// cpuIn returns where v has a cpu request or limit, and how much. A container without
// a request gets its limit.
func cpuIn(v any, path string) (out []string) {
	switch v := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			at := path + "." + k
			if text, ok := amount(v[k]); ok && k == "cpu" && (strings.HasSuffix(path, ".requests") || strings.HasSuffix(path, ".limits")) {
				out = append(out, at, text)
				continue
			}
			out = append(out, cpuIn(v[k], at)...)
		}
	case []any:
		for _, item := range v {
			at := path
			if fields, ok := item.(map[string]any); ok {
				if name, ok := fields["name"].(string); ok {
					at += "[" + name + "]"
				}
			}
			out = append(out, cpuIn(item, at)...)
		}
	}
	return out
}

// amount returns the same text for equal amounts.
func amount(v any) (string, bool) {
	switch v := v.(type) {
	case string:
		if q, err := resource.ParseQuantity(v); err == nil {
			return strconv.FormatInt(q.MilliValue(), 10), true
		}
		return v, true
	case float64:
		return strconv.FormatInt(int64(math.Ceil(v*1000-1e-9)), 10), true
	}
	return "", false
}
