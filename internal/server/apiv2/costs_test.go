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

package apiv2

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

const openCostMetrics = `# HELP node_cpu_hourly_cost per core
node_cpu_hourly_cost{node="big"} 0.04
node_cpu_hourly_cost{node="small"} 0.02
node_ram_hourly_cost{node="big"} 0.005
node_ram_hourly_cost{node="small"} 0.0025
node_gpu_hourly_cost{node="big"} 1
node_gpu_count{node="big"} 1
node_total_hourly_cost{node="big"} 1.4
kube_node_status_capacity_cpu_cores{node="big"} 8
kube_node_status_capacity_memory_bytes{node="big"} 17179869184
kube_node_status_allocatable_cpu_cores{node="big"} 7
kube_node_status_allocatable_memory_bytes{node="big"} 16106127360
kube_node_status_capacity_cpu_cores{node="small"} 4
kube_node_status_capacity_memory_bytes{node="small"} 8589934592
kube_node_status_allocatable_cpu_cores{node="small"} 3
kube_node_status_allocatable_memory_bytes{node="small"} 7516192768
container_cpu_allocation{node="big",namespace="apps",pod="web-1",container="app"} 2
container_cpu_allocation{node="small",namespace="shop",pod="cart-1",container="app"} 1
container_memory_allocation_bytes{node="big",namespace="apps",pod="web-1",container="app"} 4294967296
container_memory_allocation_bytes{node="small",namespace="shop",pod="cart-1",container="proxy"} 1073741824
container_gpu_allocation{node="big",namespace="apps",pod="web-1",container="app"} 1
pv_hourly_cost{persistentvolume="data"} 0.1
kubecost_load_balancer_cost{namespace="apps",service="web"} 0.03
kubecost_cluster_management_cost 0.1
`

const openCostAllocations = `{"code":200,"data":[{
"one/apps/deployment/web":{"properties":{"cluster":"one","namespace":"apps","controllerKind":"deployment","controller":"web"},
 "cpuCores":2,"cpuCost":3,"cpuCostAdjustment":1,"cpuEfficiency":0.5,"ramBytes":2147483648,"ramCost":1,"ramEfficiency":0.25,"gpuCost":2,"pvCost":0.5,
 "networkCost":0.25,"loadBalancerCost":0.25,"sharedCost":0.5,"externalCost":0.5,"totalCost":9,"totalEfficiency":0.45},
"one/shop/deployment/web":{"properties":{"cluster":"one","namespace":"shop","controllerKind":"deployment","controller":"web"},
 "cpuCores":1,"cpuCost":12,"cpuEfficiency":1,"totalCost":12,"totalEfficiency":1},
"one/shop/__unallocated__/__unallocated__":{"properties":{"cluster":"one","namespace":"shop"},"totalCost":0},
"nothing":null}]}`

// openCost returns an Atelier with an OpenCost that records what it is asked.
func openCost(t *testing.T, allocations string, asked *url.Values) *autoscalingv1alpha1.Atelier {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/metrics" {
			_, _ = fmt.Fprint(w, openCostMetrics)
			return
		}
		*asked = r.URL.Query()
		if allocations == "" {
			w.WriteHeader(http.StatusBadGateway)
		}
		_, _ = fmt.Fprint(w, allocations)
	}))
	t.Cleanup(srv.Close)
	a := prometheus(t)
	a.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: srv.URL}
	return a
}

func TestCosts(t *testing.T) {
	var asked url.Values
	c := newTester(t, Options{}, openCost(t, openCostAllocations, &asked))
	var costs Costs
	c.get("/costs?groupBy=controller", &costs)
	assert.Equal(t, "7d", asked.Get("window"))
	assert.Equal(t, "cluster,namespace,controllerKind,controller", asked.Get("aggregate"))
	require.Len(t, costs.Items, 3)
	assert.Equal(t, CostItem{
		Name: "web", OpenCostCluster: ptr.To("one"), Namespace: ptr.To("apps"), Kind: ptr.To("deployment"),
		Costs: CostAmounts{
			Total: 9, CPU: 4, Memory: 1, Gpu: 2, Storage: 0.5, Network: 0.25, LoadBalancer: 0.25, Shared: 0.5, External: 0.5, CPUCores: 2, MemoryGiB: 2,
			CPUEfficiency: ptr.To(0.5), MemoryEfficiency: ptr.To(0.25), Efficiency: ptr.To(0.45),
		},
	}, costs.Items[1])
	assert.Equal(t, "shop", *costs.Items[0].Namespace, "the same name in another namespace")
	assert.Nil(t, costs.Items[0].Costs.MemoryEfficiency)
	assert.Equal(t, "__unallocated__", costs.Items[2].Name)
	assert.InDelta(t, 21, costs.Totals.Total, 1e-9)
	assert.InDelta(t, (4*0.5+12)/16, *costs.Totals.CPUEfficiency, 1e-9)

	c.get("/costs?groupBy=controller&namespace=apps&window=24h", &costs)
	assert.Equal(t, "24h", asked.Get("window"))
	assert.Len(t, costs.Items, 1)
	assert.InDelta(t, 9, costs.Totals.Total, 1e-9)
	c.get("/costs?namespace=none", &costs)
	assert.Equal(t, "cluster,namespace", asked.Get("aggregate"))
	assert.Empty(t, costs.Items)
	assert.Nil(t, costs.Totals.Efficiency)

	for _, query := range []string{"window=1", "window=7d%26aggregate%3Dpod", "window=", "groupBy=pod"} {
		c.problem("/costs?"+query, http.StatusBadRequest, "invalid_parameter")
	}
}

func TestCurrentCosts(t *testing.T) {
	var asked url.Values
	c := newTester(t, Options{}, openCost(t, openCostAllocations, &asked))
	var now CurrentCosts
	c.get("/costs/current", &now)
	assert.Equal(t, ResourceAmounts{CPUCores: 12, MemoryGiB: 24, Gpus: ptr.To(1.0)}, now.Capacity)
	assert.Equal(t, ResourceAmounts{CPUCores: 10, MemoryGiB: 22}, now.Allocatable)
	assert.Equal(t, ResourceAmounts{CPUCores: 3, MemoryGiB: 5, Gpus: ptr.To(1.0)}, now.Allocated)
	assert.Equal(t, 2, now.Pods)
	assert.Equal(t, 3, now.Containers)
	require.Len(t, now.Nodes, 2)
	assert.Equal(t, "big", now.Nodes[0].Name)
	assert.InDelta(t, 1.4, now.Nodes[0].Hourly, 1e-9)
	assert.InDelta(t, 4*0.02+8*0.0025, now.Nodes[1].Hourly, 1e-9, "without a total it is the sum")
	assert.InDelta(t, 8*0.04+4*0.02, now.Hourly.CPU, 1e-9)
	assert.InDelta(t, 1.4+0.1+0.1+0.03+0.1, now.Hourly.Total, 1e-9)
	assert.InDelta(t, now.Hourly.Total*730, now.PerMonth, 1e-9)
	assert.Equal(t, "apps", now.Namespaces[0].Name)
	assert.InDelta(t, 2*0.04+4*0.005+1, now.Namespaces[0].Hourly, 1e-9)
	assert.InDelta(t, 1*0.02+1*0.0025, now.Namespaces[1].Hourly, 1e-9)
	assert.Equal(t, "web-1", now.TopCPU[0].Pod)
	assert.InDelta(t, 80, now.TopMemory[0].Percent, 1e-9)
}

func TestCostsUnavailable(t *testing.T) {
	var asked url.Values
	newTester(t, Options{}).problem("/costs", http.StatusNotFound, "atelier_not_found")
	newTester(t, Options{}, prometheus(t)).problem("/costs/current", http.StatusNotFound, "opencost_not_found")
	c := newTester(t, Options{}, openCost(t, "", &asked))
	c.problem("/costs", http.StatusInternalServerError, "internal_error")
	c = newTester(t, Options{}, openCost(t, `{"data":[{},{}]}`, &asked))
	c.problem("/costs", http.StatusInternalServerError, "internal_error")

	db := databasetest.New(t)
	c = newTester(t, Options{Database: db}, openCost(t, openCostAllocations, &asked))
	key := limitedKey(t, db, home)
	for _, path := range []string{"/costs", "/costs/current"} {
		c.problem(path, http.StatusForbidden, "forbidden", "X-API-Key", key)
	}
}
