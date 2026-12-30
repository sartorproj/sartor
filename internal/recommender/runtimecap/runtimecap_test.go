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

package runtimecap

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func env(kv ...string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, corev1.EnvVar{Name: kv[i], Value: kv[i+1]})
	}
	return out
}

func single(t *testing.T, c corev1.Container) Cap {
	t.Helper()
	r := Detect(c)
	require.Len(t, r.Caps, 1, "warnings: %v", r.Warnings)
	return r.Caps[0]
}

func TestDetect_NodeHeap(t *testing.T) {
	tests := []struct {
		name    string
		c       corev1.Container
		bytes   int64
		setting string
		source  string
	}{
		{"equals form in args", corev1.Container{Command: []string{"node"}, Args: []string{"--max-old-space-size=4096", "app.js"}},
			4096 * mib, "--max-old-space-size=4096", "args"},
		{"separate value", corev1.Container{Command: []string{"node", "--max-old-space-size", "512", "app.js"}},
			512 * mib, "--max-old-space-size 512", "command"},
		{"underscore spelling", corev1.Container{Args: []string{"--max_old_space_size=256"}},
			256 * mib, "--max_old_space_size=256", "args"},
		{"inside a shell script", corev1.Container{Command: []string{"sh", "-c", "exec node --max-old-space-size=1024 server.js"}},
			1024 * mib, "--max-old-space-size=1024", "command"},
		{"quoted inside a shell script", corev1.Container{Command: []string{"sh", "-c", `node "--max-old-space-size=768" app.js`}},
			768 * mib, "--max-old-space-size=768", "command"},
		{"among other flags in NODE_OPTIONS", corev1.Container{Env: env("NODE_OPTIONS", "--enable-source-maps --max-old-space-size=2048 --trace-warnings")},
			2048 * mib, "--max-old-space-size=2048", "env NODE_OPTIONS"},
		{"$(VAR) expanded from a literal variable", corev1.Container{
			Env: env("HEAP_MB", "300"), Args: []string{"--max-old-space-size=$(HEAP_MB)"}},
			300 * mib, "--max-old-space-size=300", "args"},
		{"$(VAR) inside NODE_OPTIONS", corev1.Container{Env: env("HEAP_MB", "640", "NODE_OPTIONS", "--max-old-space-size=$(HEAP_MB)")},
			640 * mib, "--max-old-space-size=640", "env NODE_OPTIONS"},
		{"command line overrides NODE_OPTIONS", corev1.Container{
			Env: env("NODE_OPTIONS", "--max-old-space-size=8192"), Args: []string{"--max-old-space-size=1024"}},
			1024 * mib, "--max-old-space-size=1024", "args"},
		{"last flag wins", corev1.Container{Args: []string{"--max-old-space-size=100", "--max-old-space-size=200"}},
			200 * mib, "--max-old-space-size=200", "args"},
		{"args follow command", corev1.Container{Command: []string{"node", "--max-old-space-size=900"}, Args: []string{"--max-old-space-size=300"}},
			300 * mib, "--max-old-space-size=300", "args"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := single(t, tt.c)
			assert.Equal(t, NodeJS, c.Runtime)
			assert.Equal(t, tt.bytes, c.Bytes)
			assert.Equal(t, tt.setting, c.Setting)
			assert.Equal(t, tt.source, c.Source)
		})
	}
}

func TestDetect_JVMHeap(t *testing.T) {
	tests := []struct {
		name  string
		c     corev1.Container
		bytes int64
	}{
		{"gigabytes", corev1.Container{Command: []string{"java", "-Xmx2g", "-jar", "app.jar"}}, 2 << 30},
		{"upper-case unit", corev1.Container{Args: []string{"-Xmx512M"}}, 512 * mib},
		{"kilobytes", corev1.Container{Args: []string{"-Xmx524288k"}}, 512 * mib},
		{"plain bytes", corev1.Container{Args: []string{"-Xmx1073741824"}}, 1 << 30},
		{"terabytes", corev1.Container{Args: []string{"-Xmx1T"}}, 1 << 40},
		{"MaxHeapSize", corev1.Container{Args: []string{"-XX:MaxHeapSize=3g"}}, 3 << 30},
		{"JAVA_TOOL_OPTIONS", corev1.Container{Env: env("JAVA_TOOL_OPTIONS", "-XX:+UseG1GC -Xmx1g")}, 1 << 30},
		{"JAVA_OPTS", corev1.Container{Env: env("JAVA_OPTS", "-Xms256m -Xmx768m")}, 768 * mib},
		{"command line overrides JAVA_TOOL_OPTIONS", corev1.Container{
			Env: env("JAVA_TOOL_OPTIONS", "-Xmx4g"), Command: []string{"java", "-Xmx1g"}}, 1 << 30},
		{"_JAVA_OPTIONS overrides the command line", corev1.Container{
			Env: env("_JAVA_OPTIONS", "-Xmx3g"), Command: []string{"java", "-Xmx1g"}}, 3 << 30},
		{"JAVA_OPTS and command line: the larger counts", corev1.Container{
			Env: env("JAVA_OPTS", "-Xmx2g"), Command: []string{"java", "-Xmx1g"}}, 2 << 30},
		{"-Xms alone is no cap, -Xmx is", corev1.Container{Args: []string{"-Xms4g", "-Xmx1g"}}, 1 << 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := single(t, tt.c)
			assert.Equal(t, JVM, c.Runtime)
			assert.Equal(t, tt.bytes, c.Bytes)
		})
	}
}

func TestDetect_GoMemLimit(t *testing.T) {
	tests := []struct {
		value string
		bytes int64
	}{
		{"900MiB", 900 * mib},
		{"2GiB", 2 << 30},
		{"1048576", 1 << 20},
		{"1048576B", 1 << 20},
		{"512KiB", 512 << 10},
		{"1TiB", 1 << 40},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			c := single(t, corev1.Container{Env: env("GOMEMLIMIT", tt.value)})
			assert.Equal(t, Go, c.Runtime)
			assert.Equal(t, tt.bytes, c.Bytes)
			assert.Equal(t, "GOMEMLIMIT="+tt.value, c.Setting)
		})
	}
}

func TestDetect_IgnoredWithWarning(t *testing.T) {
	tests := []struct {
		name string
		c    corev1.Container
		want string
	}{
		{"node with a unit", corev1.Container{Args: []string{"--max-old-space-size=4g"}}, "whole number of MiB"},
		{"node fraction", corev1.Container{Args: []string{"--max-old-space-size=1.5"}}, "whole number of MiB"},
		{"node negative", corev1.Container{Args: []string{"--max-old-space-size=-1"}}, "whole number of MiB"},
		{"node zero", corev1.Container{Args: []string{"--max-old-space-size=0"}}, "leaves the heap size to Node.js"},
		{"node without value", corev1.Container{Args: []string{"--max-old-space-size"}}, "has no value"},
		{"node followed by a flag", corev1.Container{Args: []string{"--max-old-space-size", "--inspect"}}, "has no value"},
		{"node with a shell variable", corev1.Container{Command: []string{"sh", "-c", "node --max-old-space-size=$HEAP app.js"}},
			"variable Sartor cannot resolve"},
		{"node with an unknown $(VAR)", corev1.Container{Args: []string{"--max-old-space-size=$(MISSING)"}}, "variable Sartor cannot resolve"},
		{"jvm decimal", corev1.Container{Args: []string{"-Xmx1.5g"}}, "whole number with an optional k, m, g or t suffix"},
		{"jvm MB suffix", corev1.Container{Args: []string{"-Xmx512MB"}}, "whole number with an optional k, m, g or t suffix"},
		{"jvm empty", corev1.Container{Args: []string{"-Xmx"}}, "whole number with an optional k, m, g or t suffix"},
		{"jvm zero", corev1.Container{Args: []string{"-Xmx0"}}, "leaves the heap size to the JVM"},
		{"go SI suffix", corev1.Container{Env: env("GOMEMLIMIT", "900M")}, "Go runtime refuses to start"},
		{"go lower-case suffix", corev1.Container{Env: env("GOMEMLIMIT", "1gib")}, "Go runtime refuses to start"},
		{"go fraction", corev1.Container{Env: env("GOMEMLIMIT", "1.5GiB")}, "Go runtime refuses to start"},
		{"go spaces", corev1.Container{Env: env("GOMEMLIMIT", " 1GiB")}, "Go runtime refuses to start"},
		{"go zero", corev1.Container{Env: env("GOMEMLIMIT", "0")}, "garbage collector running continuously"},
		{"go unresolved", corev1.Container{Env: env("GOMEMLIMIT", "$(LIMIT)")}, "variable Sartor cannot resolve"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Detect(tt.c)
			assert.Empty(t, r.Caps)
			require.Len(t, r.Warnings, 1)
			assert.Contains(t, r.Warnings[0], tt.want)
		})
	}
}

func TestDetect_NoCap(t *testing.T) {
	for name, c := range map[string]corev1.Container{
		"empty":             {},
		"unrelated flags":   {Command: []string{"node", "--max-semi-space-size=64", "--max-old-space-size-percentage=75", "app.js"}},
		"GOMEMLIMIT off":    {Env: env("GOMEMLIMIT", "off")},
		"GOMEMLIMIT empty":  {Env: env("GOMEMLIMIT", "")},
		"GOMEMLIMIT max":    {Env: env("GOMEMLIMIT", "9223372036854775807")},
		"huge heap":         {Args: []string{"-Xmx99999999t"}},
		"escaped reference": {Args: []string{"echo", "$$(HEAP)"}},
		"other variables":   {Env: env("APP_MEMORY", "-Xmx1g")},
	} {
		t.Run(name, func(t *testing.T) {
			r := Detect(c)
			assert.Empty(t, r.Caps)
			assert.Empty(t, r.Warnings)
		})
	}
}

func TestDetect_EnvReferences(t *testing.T) {
	t.Run("valueFrom ConfigMap", func(t *testing.T) {
		r := Detect(corev1.Container{Env: []corev1.EnvVar{{Name: "NODE_OPTIONS", ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "example-config"}, Key: "node"},
		}}}})
		assert.Empty(t, r.Caps)
		require.Len(t, r.Warnings, 1)
		assert.Contains(t, r.Warnings[0], "NODE_OPTIONS is set from ConfigMap example-config key node")
	})
	t.Run("valueFrom Secret, field and resource", func(t *testing.T) {
		r := Detect(corev1.Container{Env: []corev1.EnvVar{
			{Name: "GOMEMLIMIT", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "example-secret"}, Key: "limit"}}},
			{Name: "JAVA_OPTS", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['heap']"}}},
			{Name: "JAVA_TOOL_OPTIONS", ValueFrom: &corev1.EnvVarSource{ResourceFieldRef: &corev1.ResourceFieldSelector{Resource: "limits.memory"}}},
			{Name: "UNWATCHED", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		}})
		assert.Empty(t, r.Caps)
		require.Len(t, r.Warnings, 3)
		assert.Contains(t, r.Warnings[0], "Secret example-secret key limit")
		assert.Contains(t, r.Warnings[1], "field metadata.annotations['heap']")
		assert.Contains(t, r.Warnings[2], "resource limits.memory")
	})
	t.Run("a variable from valueFrom is not expanded", func(t *testing.T) {
		r := Detect(corev1.Container{
			Env:  []corev1.EnvVar{{Name: "HEAP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}},
			Args: []string{"--max-old-space-size=$(HEAP)"},
		})
		assert.Empty(t, r.Caps)
		require.Len(t, r.Warnings, 1)
		assert.Contains(t, r.Warnings[0], "cannot resolve")
	})
	t.Run("envFrom warns about the variables not set explicitly", func(t *testing.T) {
		r := Detect(corev1.Container{
			EnvFrom: []corev1.EnvFromSource{
				{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "example-config"}}},
				{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "example-secret"}}},
			},
			Env: env("NODE_OPTIONS", "--max-old-space-size=1024"),
		})
		require.Len(t, r.Caps, 1, "an explicit variable still counts")
		require.Len(t, r.Warnings, 1)
		assert.Contains(t, r.Warnings[0], "ConfigMap example-config, Secret example-secret")
		assert.NotContains(t, r.Warnings[0], "NODE_OPTIONS", "explicit env overrides envFrom")
		assert.Contains(t, r.Warnings[0], "GOMEMLIMIT")
	})
	t.Run("envFrom with every variable explicit", func(t *testing.T) {
		c := corev1.Container{EnvFrom: []corev1.EnvFromSource{{Prefix: "X_"}}}
		for _, n := range WatchedVariables {
			c.Env = append(c.Env, corev1.EnvVar{Name: n})
		}
		assert.Empty(t, Detect(c).Warnings)
	})
	t.Run("duplicate variables: the last one wins", func(t *testing.T) {
		c := single(t, corev1.Container{Env: env("GOMEMLIMIT", "4GiB", "GOMEMLIMIT", "1GiB")})
		assert.Equal(t, int64(1<<30), c.Bytes)
	})
	t.Run("a later valueFrom hides an earlier literal", func(t *testing.T) {
		r := Detect(corev1.Container{Env: []corev1.EnvVar{
			{Name: "GOMEMLIMIT", Value: "1GiB"},
			{Name: "GOMEMLIMIT", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		}})
		assert.Empty(t, r.Caps)
		assert.Len(t, r.Warnings, 1)
	})
}

func TestDetect_SeveralRuntimes(t *testing.T) {
	r := Detect(corev1.Container{
		Command: []string{"java", "-Xmx1g", "-jar", "app.jar"},
		Env:     env("GOMEMLIMIT", "2GiB", "NODE_OPTIONS", "--max-old-space-size=512"),
	})
	require.Len(t, r.Caps, 3)
	assert.Equal(t, []Runtime{Go, JVM, NodeJS}, []Runtime{r.Caps[0].Runtime, r.Caps[1].Runtime, r.Caps[2].Runtime})
}

func TestMinimumLimit(t *testing.T) {
	c := Cap{Bytes: 4096 * mib}
	assert.Equal(t, 5120*mib, c.MinimumLimit(DefaultOverhead(NodeJS)), "25% of 4Gi")
	small := Cap{Bytes: 100 * mib}
	assert.Equal(t, 164*mib, small.MinimumLimit(DefaultOverhead(NodeJS)), "at least 64Mi")
	assert.Equal(t, 228*mib, small.MinimumLimit(DefaultOverhead(JVM)), "at least 128Mi")
	assert.Equal(t, 132*mib, small.MinimumLimit(DefaultOverhead(Go)), "at least 32Mi")
	odd := Cap{Bytes: 1000}
	assert.Equal(t, mib, odd.MinimumLimit(Overhead{}), "rounded up to a MiB")
	assert.Equal(t, 1100*mib, Cap{Bytes: 1000 * mib}.MinimumLimit(DefaultOverhead(Go)))
	assert.Positive(t, Cap{Bytes: noCapAbove}.MinimumLimit(Overhead{Percent: 1000}), "no overflow")
	q := Quantity(5120 * mib)
	assert.Equal(t, "5Gi", q.String())
}

func TestParse(t *testing.T) {
	const source = "spec.setting"
	for _, tt := range []struct {
		runtime  Runtime
		value    string
		bytes    int64
		warnings int
	}{
		{JVM, "4g", 4 << 30, 0},
		{JVM, "-Xms1g -Xmx2048m -XX:+UseG1GC", 2 << 30, 0},
		{JVM, "-XX:MaxRAMPercentage=75", 0, 0},
		{JVM, "", 0, 0},
		{JVM, "-Xmx$(HEAP)", 0, 1},
		{PostgreSQL, "256MB", 256 << 20, 0},
		{PostgreSQL, "1GB", 1 << 30, 0},
		{PostgreSQL, "16384", 128 << 20, 0},
		{PostgreSQL, "", 0, 0},
		{PostgreSQL, "a lot", 0, 1},
		{PostgreSQL, "99999999999999999999GB", 0, 0},
		{PostgreSQL, "9000000TB", 0, 0},
	} {
		got := Parse(tt.runtime, tt.value, source)
		if len(got.Warnings) != tt.warnings {
			t.Errorf("%s %q: warnings %v", tt.runtime, tt.value, got.Warnings)
		}
		var bytes int64
		if len(got.Caps) > 0 {
			bytes = got.Caps[0].Bytes
			if got.Caps[0].Source != source {
				t.Errorf("%s %q: source %q", tt.runtime, tt.value, got.Caps[0].Source)
			}
		}
		if bytes != tt.bytes {
			t.Errorf("%s %q: %d bytes, want %d", tt.runtime, tt.value, bytes, tt.bytes)
		}
	}
}

func TestRelevant(t *testing.T) {
	for _, tt := range []struct {
		runtime     Runtime
		value, want string
	}{
		{JVM, " 2g ", "2g"},
		{JVM, "-Dpassword=x -Xms1g '-Xmx2g' -XX:MaxHeapSize=3g -Xmx$MAX", "-Xmx2g -XX:MaxHeapSize=3g -Xmx$MAX"},
		{JVM, "password", ""},
		{PostgreSQL, "1GB", "1GB"},
		{PostgreSQL, "25 percent", "25 percent"},
		{PostgreSQL, strings.Repeat("x", 65), ""},
		{Go, "1GiB", ""},
	} {
		assert.Equal(t, tt.want, Relevant(tt.runtime, tt.value))
		if len(tt.value) <= 64 {
			assert.Equal(t, Parse(tt.runtime, tt.value, "x"), Parse(tt.runtime, Relevant(tt.runtime, tt.value), "x"))
		}
	}
}

func TestWithoutValues(t *testing.T) {
	for _, r := range []Result{
		Detect(corev1.Container{Args: []string{"--max-old-space-size", "hunter2", "-XX:MaxHeapSize=hunter2", "-Xmxhunter2", "-Xmx$(hunter2)"}}),
		Detect(corev1.Container{Env: []corev1.EnvVar{{Name: "GOMEMLIMIT", Value: "hunter2"}}}),
		Parse(PostgreSQL, "hunter2", "env X"),
		Parse(JVM, "0", "env X"),
	} {
		require.NotEmpty(t, r.Warnings)
		require.Len(t, r.WithoutValues, len(r.Warnings))
		for i, w := range r.WithoutValues {
			assert.NotContains(t, w, "hunter2")
			assert.NotEqual(t, r.Warnings[i], w)
		}
	}
	got := Detect(corev1.Container{Args: []string{"--max-old-space-size hunter2"}}).WithoutValues
	assert.Equal(t, []string{"Ignored malformed --max-old-space-size in args: the value must be a whole number of MiB"}, got)
}
