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

package savings

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
)

func quantity(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}

func TestRequestDelta(t *testing.T) {
	d := RequestDelta(quantity("500m"), quantity("200m"), true, 3)
	require.NotNil(t, d)
	assert.InDelta(t, 900, *d, 0)
	d = RequestDelta(quantity("1Gi"), quantity("2Gi"), false, 2)
	require.NotNil(t, d)
	assert.InDelta(t, -2*(1<<30), *d, 0)

	assert.Nil(t, RequestDelta(nil, quantity("1"), true, 1))
	assert.Nil(t, RequestDelta(quantity("1"), nil, true, 1))
	assert.Nil(t, RequestDelta(quantity("-1"), quantity("1"), true, 1))
	assert.Nil(t, RequestDelta(quantity("1"), quantity("1e12"), true, 1), "implausibly large")
}

func TestNewCost(t *testing.T) {
	c := NewCost(2, 0.5)
	assert.InDelta(t, 1.5, c.NetPerHour, 1e-9)
	assert.InDelta(t, 1.5*730, c.NetPerMonth, 1e-6)
	assert.InDelta(t, 2*730, c.ReclaimablePerMonth, 1e-6)
	assert.InDelta(t, 0.5*730, c.IncreasePerMonth, 1e-6)
}

func TestPods(t *testing.T) {
	replicas, negative, hour := int32(3), int64(-1), int64(3600)
	assert.InDelta(t, 3, *Pods(&replicas, nil), 0)
	assert.InDelta(t, 1.0/24, *Pods(nil, &hour), 1e-9, "one pod for an hour a day")
	assert.InDelta(t, 1.0/24, *Pods(&replicas, &hour), 1e-9)
	assert.InDelta(t, 0, *Pods(nil, new(int64)), 0, "suspended")
	assert.Nil(t, Pods(nil, nil))
	assert.Nil(t, Pods(nil, &negative))
}
