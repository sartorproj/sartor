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
	"flag"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/sartorproj/sartor/internal/service"
)

// discoverFlags are the --auto-discover flags.
type discoverFlags struct {
	enabled    bool
	interval   time.Duration
	namespaces string
	cluster    string
	readNodes  bool
}

func (f *discoverFlags) bind(fs *flag.FlagSet) {
	fs.BoolVar(&f.enabled, "auto-discover", false,
		"Scan the workloads of the cluster at start and every --auto-discover-interval, and serve the savings report on "+
			"/api/v1/discovery/report. With --enable-analysis, the clusters with an agent are scanned too, for the API v2. "+
			"Only reads.")
	fs.DurationVar(&f.interval, "auto-discover-interval", service.DefaultDiscoveryInterval,
		fmt.Sprintf("Time from the end of a scan to the next one, at least %s.", service.MinDiscoveryInterval))
	fs.StringVar(&f.namespaces, "auto-discover-namespaces", "",
		"Comma-separated namespaces to scan. Empty (default) scans all.")
	fs.StringVar(&f.cluster, "auto-discover-cluster", "",
		"Value of the Atelier's prometheus.clusterLabel or metricsSource.clickhouse.clusterAttribute for this cluster. "+
			"Required when the Atelier sets it.")
	fs.BoolVar(&f.readNodes, "auto-discover-read-nodes", false,
		"Read the machine types of this cluster's GPU nodes from the Kubernetes API when the metrics don't have them. "+
			"Needs permission to list nodes.")
}

// options returns nil when discovery is off.
func (f *discoverFlags) options() (*service.DiscoveryOptions, error) {
	if !f.enabled {
		return nil, nil
	}
	if f.interval < service.MinDiscoveryInterval {
		return nil, fmt.Errorf("--auto-discover-interval must be at least %s", service.MinDiscoveryInterval)
	}
	opts := &service.DiscoveryOptions{Interval: f.interval, Cluster: f.cluster, ReadNodes: f.readNodes}
	for ns := range strings.SplitSeq(f.namespaces, ",") {
		if ns = strings.TrimSpace(ns); ns == "" {
			continue
		}
		if errs := validation.IsDNS1123Label(ns); len(errs) > 0 {
			return nil, fmt.Errorf("--auto-discover-namespaces: %q is not a namespace name", ns)
		}
		opts.Namespaces = append(opts.Namespaces, ns)
	}
	return opts, nil
}
