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

package record

import (
	"regexp"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/redact"
)

// maxText is how long a message can be.
const maxText = 512

const leftOut = "(details left out)"

// textOf returns a message without what may be a credential or personal. Names of Secrets
// stay: a missing one is often why a rollout fails. It isn't enough for what has a command
// or its output in it, because no pattern finds a password there.
func textOf(message string) string {
	message = strings.ToValidUTF8(message, "\uFFFD")
	if len(message) > 8<<10 {
		message = strings.ToValidUTF8(message[:8<<10], "")
	}
	message, _ = redact.Log(message)
	return limitText(message)
}

func limitText(message string) string {
	if len(message) <= maxText {
		return message
	}
	const more = "…"
	return strings.ToValidUTF8(message[:maxText-len(more)], "") + more
}

const (
	nameRE = `[a-z0-9][a-z0-9.-]{0,252}`
	keyRE  = `[-._A-Za-z0-9]{1,253}`
	listRE = `\[[-a-z0-9. ,]*\]`
	timeRE = `(?:[0-9]{1,6}(?:\.[0-9]{1,9})?(?:ns|us|µs|ms|s|m|h)){1,3}`
)

var (
	// riskyRE finds messages with a command, its output or a value of the object in them.
	riskyRE = regexp.MustCompile(`(?i)\bprobe (?:failed|warning|errored)|lifecycle hook|(?:PostStart|PreStop)Hook|(?:Create|Start)Container hook` +
		`|^Error: |\bexec\b|\b(?:command|cmd|arguments?|args|output|stdout|stderr|env|environment)\b|\b(?:invalid|unsupported|duplicate) value\b`)

	// wholeRE are messages that only have names in them.
	wholeRE = regexp.MustCompile(`^(?:` + strings.Join([]string{
		`Error: (?:secret|configmap) "` + nameRE + `" not found`,
		`Error: couldn't find key ` + keyRE + ` in (?:ConfigMap|Secret) ` + nameRE + `/` + nameRE,
		`Error: (?:ErrImagePull|ImagePullBackOff|ErrImageNeverPull|InvalidImageName|ImageInspectError|RegistryUnavailable|SignatureValidationFailed)`,
		`Error: container has runAsNonRoot and image will run as root \(pod: "[-a-z0-9._()]{1,350}", container: ` + nameRE + `\)`,
		`MountVolume\.SetUp failed for volume "` + nameRE + `" : (?:secret|configmap) "` + nameRE + `" not found`,
		`MountVolume\.SetUp failed for volume "` + nameRE + `" : (?:(?:secret|configmap) )?references non-existent (?:secret|config) key: ` + keyRE,
		`MountVolume\.SetUp failed for volume "` + nameRE + `" : failed to sync (?:secret|configmap) cache: timed out waiting for the condition`,
		`MountVolume\.SetUp failed for volume "` + nameRE + `" : object "` + nameRE + `"/"` + nameRE + `" not registered`,
		`Unable to attach or mount volumes: unmounted volumes=` + listRE + `, unattached volumes=` + listRE + `(?:, failed to process volumes=` + listRE + `)?: ` +
			`(?:timed out waiting for the condition|context deadline exceeded)`,
	}, `|`) + `)$`)

	// headRE is what failed.
	headRE = regexp.MustCompile(`^(?:(?:(?:Readiness|Liveness|Startup) probe (?:failed|warning|errored)|(?:Exec|HTTP|TCP|Sleep) lifecycle hook` +
		`|(?:PostStart|PreStop)Hook failed|Internal Pre(?:Create|Start)Container hook failed|Failed to create pod sandbox|Unable to get pod sandbox status|Failed to prepare dynamic resources|Error creating|Error syncing pod|[Ee]rror killing pod|Error)\b|(?:Mount|Unmount|Map|Unmap)Volume\.[A-Za-z]{1,40} failed for volume "` + nameRE + `")`)

	statusRE  = regexp.MustCompile(`HTTP probe failed with statuscode: [0-9]{3}\b`)
	timeoutRE = regexp.MustCompile(`\btimed out after (` + timeRE + `)(?:\W|$)|\b[Tt]imeout: failed to connect service "[^"]*" within (` + timeRE + `)(?:\W|$)` +
		`|\btimeout: health rpc did not complete within (` + timeRE + `)(?:\W|$)`)
	exitRE    = regexp.MustCompile(`\b(?:exited with(?: code)?|exit status|exit code:?) ([0-9]{1,3})\b`)
	servingRE = regexp.MustCompile(`service unhealthy \(responded with "(?:NOT_SERVING|UNKNOWN|SERVICE_UNKNOWN)"\)`)
)

// causes are other parts of messages that have a fixed text.
var causes = []string{
	"context deadline exceeded", "Client.Timeout exceeded while awaiting headers", "i/o timeout", "connection refused", "connection reset by peer",
	"no route to host", "network is unreachable", "no such host", "server gave HTTP response to HTTPS client", "certificate signed by unknown authority",
	"certificate has expired or is not yet valid", "stopped after 10 redirects", "executable file not found in $PATH", "no such file or directory",
	"permission denied", "operation not permitted", "read-only file system", "exec format error", "is a directory", "not a directory",
	"cannot allocate memory", "no space left on device", "device or resource busy", "address already in use", "container not running",
	"wrong fs type, bad option, bad superblock", "cni plugin not initialized", "timed out waiting for the condition", "OOM-killed",
}

// ofKubelet are the reasons of warnings of the kubelet that have no command, output or value
// in their message.
var ofKubelet = []string{
	"BackOff", "ContainerGCFailed", "DNSConfigForming", "ErrImageNeverPull", "Evicted", "EvictionThresholdMet", "ExceededGracePeriod",
	"FailedToRetrieveImagePullSecret", "FreeDiskSpaceFailed", "HostPortConflict", "ImageGCFailed", "InspectFailed", "InvalidDiskCapacity",
	"NetworkNotReady", "NodeAffinity", "NodeNotReady", "NodeShutdown", "OutOfcpu", "OutOfmemory", "OutOfpods", "OutOfephemeral-storage",
	"Preempting", "Rebooted", "SystemOOM", "TopologyAffinityError",
}

// warningOf returns what may be known of the message of a warning. The kubelet writes the
// commands of probes and hooks into some, with the values of variables, and what they and
// other programs wrote. Of these only what failed, exit codes, times and fixed texts stay.
func warningOf(reason, message string, kubelet bool) string {
	message = strings.TrimPrefix(message, "(combined from similar events): ")
	pull := strings.HasPrefix(message, "Failed to pull image ")
	switch {
	case message == "" || wholeRE.MatchString(message):
	case kubelet && !pull && !slices.Contains(ofKubelet, reason),
		!kubelet && riskyRE.MatchString(message),
		slices.Contains([]string{"Unhealthy", "ProbeWarning", "FailedPostStartHook", "FailedPreStopHook"}, reason):
		return limitText(knownParts(message))
	}
	return textOf(message)
}

func knownParts(message string) string {
	head := headRE.FindString(message)
	if strings.HasSuffix(head, "hook") {
		head += " failed"
	}
	var parts []string
	add := func(part string) {
		if !slices.Contains(parts, part) {
			parts = append(parts, part)
		}
	}
	for _, re := range []*regexp.Regexp{statusRE, servingRE} {
		if part := re.FindString(message); part != "" {
			add(part)
		}
	}
	for _, m := range exitRE.FindAllStringSubmatch(message, 2) {
		add("exit code " + m[1])
	}
	if m := timeoutRE.FindStringSubmatch(message); m != nil {
		add("timed out after " + m[1] + m[2] + m[3])
	}
	for _, cause := range causes {
		if strings.Contains(message, cause) {
			add(cause)
		}
	}
	known := strings.Join(parts, ", ")
	if head != "" && known != "" {
		known = ": " + known
	}
	if known = head + known; known == strings.TrimSpace(message) {
		return known
	}
	return strings.TrimSpace(known + " " + leftOut)
}
