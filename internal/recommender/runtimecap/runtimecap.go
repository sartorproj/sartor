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

// Package runtimecap finds runtime heap and memory caps (Node.js
// --max-old-space-size, JVM -Xmx, GOMEMLIMIT) in a container spec. A
// memory limit below such a cap gets the container OOM-killed before the
// runtime reacts to memory pressure.
package runtimecap

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Runtime is a language runtime with a configurable memory cap.
type Runtime string

const (
	NodeJS Runtime = "nodejs"
	JVM    Runtime = "jvm"
	Go     Runtime = "go"
	// PostgreSQL is not a runtime, but takes shared_buffers from the start.
	PostgreSQL Runtime = "postgresql"
)

const (
	mib = int64(1) << 20
	// noCapAbove treats larger caps (such as GOMEMLIMIT=math.MaxInt64) as
	// "no cap".
	noCapAbove = int64(1) << 50
)

// Cap is a memory cap in effect for a container.
type Cap struct {
	Runtime Runtime
	// Setting is the flag or variable as written.
	Setting string
	// Source is where it was found: "command", "args" or "env NAME".
	Source string
	// Bytes is the cap.
	Bytes int64
}

// Result is what Detect found.
type Result struct {
	// Caps holds the effective cap of each runtime, at most one per runtime.
	Caps []Cap
	// Warnings are settings that could not be read or were ignored.
	Warnings []string
	// WithoutValues are the Warnings without what is written in the settings, which
	// can come from any other variable.
	WithoutValues []string
}

// Overhead is memory a runtime uses outside its cap.
type Overhead struct {
	Percent int64
	Min     int64
}

// DefaultOverhead returns the default overhead of a runtime: heaps of
// Node.js and the JVM leave stacks, code and native buffers outside the
// cap; GOMEMLIMIT already covers the whole Go runtime.
func DefaultOverhead(r Runtime) Overhead {
	switch r {
	case NodeJS:
		return Overhead{Percent: 25, Min: 64 * mib}
	case JVM, PostgreSQL:
		return Overhead{Percent: 25, Min: 128 * mib}
	default:
		return Overhead{Percent: 10, Min: 32 * mib}
	}
}

// MinimumLimit returns the cap plus the overhead, rounded up to a MiB.
func (c Cap) MinimumLimit(o Overhead) int64 {
	extra := c.Bytes / 100 * o.Percent
	if extra < o.Min {
		extra = o.Min
	}
	if c.Bytes > math.MaxInt64/2-extra {
		return math.MaxInt64 / 2
	}
	total := c.Bytes + extra
	return (total + mib - 1) / mib * mib
}

// Quantity returns b bytes as a binary quantity.
func Quantity(b int64) resource.Quantity {
	return *resource.NewQuantity(b, resource.BinarySI)
}

// Variables that carry runtime options.
const (
	envNodeOptions      = "NODE_OPTIONS"
	envJavaToolOptions  = "JAVA_TOOL_OPTIONS"
	envJavaOpts         = "JAVA_OPTS"
	envJDKJavaOptions   = "JDK_JAVA_OPTIONS"
	envJavaOptionsAfter = "_JAVA_OPTIONS"
	envGoMemLimit       = "GOMEMLIMIT"
)

// WatchedVariables are the environment variables Detect reads.
var WatchedVariables = []string{
	envNodeOptions, envJavaToolOptions, envJavaOpts, envJDKJavaOptions, envJavaOptionsAfter, envGoMemLimit,
}

// finding is one cap setting; rank orders the sources of a runtime by
// precedence (higher wins), and within a source the last setting wins.
type finding struct {
	Cap
	rank  int
	group string
}

// Detect returns the memory caps of the container. It reads the command,
// the args and the literal environment; values it cannot resolve are
// reported as warnings and never fail the detection.
func Detect(c corev1.Container) Result {
	d := &detector{env: map[string]string{}}
	d.readEnv(c)

	// Command-line options take precedence over NODE_OPTIONS and
	// JAVA_TOOL_OPTIONS/JDK_JAVA_OPTIONS; _JAVA_OPTIONS overrides them all.
	// JAVA_OPTS is expanded into the command line by start scripts.
	d.scan(c.Command, "command", 2)
	d.scan(c.Args, "args", 2)
	for _, v := range []struct {
		name string
		rank int
	}{
		{envNodeOptions, 1}, {envJavaToolOptions, 0}, {envJDKJavaOptions, 1}, {envJavaOpts, 2}, {envJavaOptionsAfter, 3},
	} {
		if val, ok := d.env[v.name]; ok {
			d.scanOptions(val, "env "+v.name, v.rank)
		}
	}
	if val, ok := d.env[envGoMemLimit]; ok {
		d.goMemLimit(val)
	}
	return Result{Caps: d.effective(), Warnings: d.warnings, WithoutValues: d.private}
}

// CanParse reports whether Parse knows how the runtime's setting is written.
func CanParse(r Runtime) bool { return r == JVM || r == PostgreSQL }

var (
	// Without a unit, shared_buffers counts blocks of 8 KiB.
	postgresSize  = regexp.MustCompile(`^([0-9]+) *(B|kB|MB|GB|TB)?$`)
	postgresUnits = map[string]int64{"": 8 << 10, "B": 1, "kB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30, "TB": 1 << 40}
)

// Parse returns the caps in a setting that is not part of a container spec. The
// value of a JVM is a heap size or command-line options, that of PostgreSQL its
// shared_buffers.
func Parse(r Runtime, value, source string) Result {
	d := &detector{}
	value = strings.TrimSpace(value)
	switch {
	case r == JVM && jvmSize.MatchString(value):
		d.jvmHeap(value, value, source, 0)
	case r == JVM:
		d.scanOptions(value, source, 0)
	case r == PostgreSQL && value != "":
		m := postgresSize.FindStringSubmatch(value)
		if m == nil {
			d.warn("Ignored malformed %s in %s: the size must be a whole number with an optional B, kB, MB, GB or TB unit",
				written{"shared_buffers " + value}, source)
			break
		}
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil && n <= noCapAbove/postgresUnits[m[2]] {
			d.add(PostgreSQL, "shared_buffers="+value, source, 0, n*postgresUnits[m[2]])
		}
	}
	return Result{Caps: d.effective(), Warnings: d.warnings, WithoutValues: d.private}
}

// Relevant returns the part of a setting for Parse that Parse reads. The rest can
// be anything, also secret.
func Relevant(r Runtime, value string) string {
	value = strings.TrimSpace(value)
	switch {
	case r == JVM && jvmSize.MatchString(value):
		return value
	case r == JVM:
		return strings.Join(slices.DeleteFunc(tokens([]string{value}), func(t string) bool {
			return !strings.HasPrefix(t, "-Xmx") && !strings.HasPrefix(t, "-XX:MaxHeapSize=")
		}), " ")
	case r == PostgreSQL && len(value) <= 64:
		return value
	}
	return ""
}

type detector struct {
	env      map[string]string
	warnings []string
	private  []string
	findings []finding
}

func (d *detector) warn(format string, args ...interface{}) {
	d.warnings = append(d.warnings, fmt.Sprintf(format, args...))
	args = slices.Clone(args)
	for i, a := range args {
		if w, ok := a.(written); ok {
			args[i] = w.name()
		}
	}
	d.private = append(d.private, fmt.Sprintf(format, args...))
}

// written is a setting with its value.
type written struct{ setting string }

func (w written) String() string { return w.setting }

func (w written) name() string {
	if strings.HasPrefix(w.setting, "-Xmx") {
		return "-Xmx"
	}
	if i := strings.IndexAny(w.setting, "= "); i > 0 {
		return w.setting[:i]
	}
	return "a size"
}

func (d *detector) readEnv(c corev1.Container) {
	watched := map[string]bool{}
	for _, n := range WatchedVariables {
		watched[n] = true
	}
	explicit := map[string]bool{}
	for _, e := range c.Env {
		explicit[e.Name] = true
		if e.ValueFrom != nil {
			delete(d.env, e.Name)
			if watched[e.Name] {
				d.warn("%s is set from %s, which Sartor cannot read; a memory cap set there is not guarded",
					e.Name, valueFromKind(e.ValueFrom))
			}
			continue
		}
		// Kubernetes expands $(VAR) from the variables defined before.
		d.env[e.Name] = expand(e.Value, d.env)
	}
	if len(c.EnvFrom) == 0 {
		return
	}
	var missing []string
	for _, n := range WatchedVariables {
		if !explicit[n] {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		d.warn("The container loads variables from %s, which Sartor cannot read; a memory cap set there (%s) is not guarded",
			envFromSources(c.EnvFrom), strings.Join(missing, ", "))
	}
}

func valueFromKind(v *corev1.EnvVarSource) string {
	switch {
	case v.ConfigMapKeyRef != nil:
		return fmt.Sprintf("ConfigMap %s key %s", v.ConfigMapKeyRef.Name, v.ConfigMapKeyRef.Key)
	case v.SecretKeyRef != nil:
		return fmt.Sprintf("Secret %s key %s", v.SecretKeyRef.Name, v.SecretKeyRef.Key)
	case v.FieldRef != nil:
		return "field " + v.FieldRef.FieldPath
	case v.ResourceFieldRef != nil:
		return "resource " + v.ResourceFieldRef.Resource
	default:
		return "a reference"
	}
}

func envFromSources(src []corev1.EnvFromSource) string {
	names := make([]string, 0, len(src))
	for _, s := range src {
		switch {
		case s.ConfigMapRef != nil:
			names = append(names, "ConfigMap "+s.ConfigMapRef.Name)
		case s.SecretRef != nil:
			names = append(names, "Secret "+s.SecretRef.Name)
		}
	}
	if len(names) == 0 {
		return "envFrom"
	}
	return strings.Join(names, ", ")
}

var varRef = regexp.MustCompile(`\$\$|\$\(([A-Za-z_][A-Za-z0-9_.-]*)\)`)

// expand resolves $(VAR) references like the kubelet; $$ escapes a $ and
// unknown references stay as written.
func expand(s string, env map[string]string) string {
	if !strings.Contains(s, "$") {
		return s
	}
	return varRef.ReplaceAllStringFunc(s, func(m string) string {
		if m == "$$" {
			return "$"
		}
		if v, ok := env[m[2:len(m)-1]]; ok {
			return v
		}
		return m
	})
}

// tokens splits command or args entries into words, so flags inside a
// shell script ("sh -c 'node --max-old-space-size=512 app.js'") are found.
func tokens(entries []string) []string {
	var out []string
	for _, e := range entries {
		for _, f := range strings.Fields(e) {
			f = strings.Trim(f, `"'`)
			if f != "" {
				out = append(out, f)
			}
		}
	}
	return out
}

func (d *detector) scan(entries []string, source string, rank int) {
	expanded := make([]string, len(entries))
	for i, e := range entries {
		expanded[i] = expand(e, d.env)
	}
	d.scanTokens(tokens(expanded), source, rank)
}

func (d *detector) scanOptions(value, source string, rank int) {
	d.scanTokens(tokens([]string{value}), source, rank)
}

var nodeFlag = regexp.MustCompile(`^--max[-_]old[-_]space[-_]size(=(.*))?$`)

func (d *detector) scanTokens(toks []string, source string, rank int) {
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if m := nodeFlag.FindStringSubmatch(t); m != nil {
			value, setting := m[2], t
			if m[1] == "" {
				if i+1 >= len(toks) || strings.HasPrefix(toks[i+1], "-") {
					d.warn("Ignored %s in %s: it has no value", t, source)
					continue
				}
				i++
				value, setting = toks[i], t+" "+toks[i]
			}
			d.nodeHeap(setting, value, source, rank)
			continue
		}
		if value, ok := strings.CutPrefix(t, "-Xmx"); ok {
			d.jvmHeap(t, value, source, rank)
			continue
		}
		if value, ok := strings.CutPrefix(t, "-XX:MaxHeapSize="); ok {
			d.jvmHeap(t, value, source, rank)
		}
	}
}

func unresolved(value string) bool {
	return strings.Contains(value, "$")
}

func (d *detector) nodeHeap(setting, value, source string, rank int) {
	if unresolved(value) {
		d.warn("Ignored %s in %s: it uses a variable Sartor cannot resolve", written{setting}, source)
		return
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		d.warn("Ignored malformed %s in %s: the value must be a whole number of MiB", written{setting}, source)
		return
	}
	if n == 0 {
		d.warn("Ignored %s in %s: 0 leaves the heap size to Node.js", written{setting}, source)
		return
	}
	if n > noCapAbove/mib {
		return
	}
	d.add(NodeJS, setting, source, rank, n*mib)
}

var jvmSize = regexp.MustCompile(`^([0-9]+)([kKmMgGtT]?)$`)

func (d *detector) jvmHeap(setting, value, source string, rank int) {
	if unresolved(value) {
		d.warn("Ignored %s in %s: it uses a variable Sartor cannot resolve", written{setting}, source)
		return
	}
	m := jvmSize.FindStringSubmatch(value)
	if m == nil {
		d.warn("Ignored malformed %s in %s: the size must be a whole number with an optional k, m, g or t suffix", written{setting}, source)
		return
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	shift := map[string]uint{"": 0, "k": 10, "m": 20, "g": 30, "t": 40}[strings.ToLower(m[2])]
	if err != nil || n > noCapAbove>>shift {
		return
	}
	if n == 0 {
		d.warn("Ignored %s in %s: 0 leaves the heap size to the JVM", written{setting}, source)
		return
	}
	d.add(JVM, setting, source, rank, n<<shift)
}

var goSize = regexp.MustCompile(`^([0-9]+)(B|KiB|MiB|GiB|TiB)?$`)

// goMemLimit parses GOMEMLIMIT like the Go runtime: a whole number of bytes
// with an optional B, KiB, MiB, GiB or TiB suffix, or "off".
func (d *detector) goMemLimit(value string) {
	setting, source := written{envGoMemLimit + "=" + value}, "env "+envGoMemLimit
	if value == "off" || value == "" {
		return
	}
	if unresolved(value) {
		d.warn("Ignored %s: it uses a variable Sartor cannot resolve", setting)
		return
	}
	m := goSize.FindStringSubmatch(value)
	if m == nil {
		d.warn("Ignored malformed %s: Go accepts a whole number with an optional B, KiB, MiB, GiB or TiB suffix "+
			"(the Go runtime refuses to start with this value)", setting)
		return
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	shift := map[string]uint{"": 0, "B": 0, "KiB": 10, "MiB": 20, "GiB": 30, "TiB": 40}[m[2]]
	if err != nil || n > noCapAbove>>shift {
		return
	}
	if n == 0 {
		d.warn("Ignored %s: a zero limit keeps the Go garbage collector running continuously", setting)
		return
	}
	d.add(Go, setting.setting, source, 0, n<<shift)
}

func (d *detector) add(r Runtime, setting, source string, rank int, b int64) {
	group := source
	if source == "command" || source == "args" {
		group = "command line"
	}
	d.findings = append(d.findings, finding{
		Cap: Cap{Runtime: r, Setting: setting, Source: source, Bytes: b}, rank: rank, group: group,
	})
}

// effective returns, per runtime, the setting of the highest-ranked source;
// within a source the last one wins, and the largest wins between sources
// of equal rank whose order is unknown (command line and JAVA_OPTS).
func (d *detector) effective() []Cap {
	best := map[Runtime]finding{}
	for _, f := range d.findings {
		b, ok := best[f.Runtime]
		if !ok || f.rank > b.rank || (f.rank == b.rank && (f.group == b.group || f.Bytes > b.Bytes)) {
			best[f.Runtime] = f
		}
	}
	out := make([]Cap, 0, len(best))
	for _, b := range best {
		out = append(out, b.Cap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Runtime < out[j].Runtime })
	return out
}
