// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package physical

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func twoWorkerTopology() Topology {
	return Topology{
		Groups: map[string]CapacityGroup{
			"cpu-a": {CoreSeconds, Known(14)}, "cpu-b": {CoreSeconds, Known(14)},
			"disk": {Bytes, Known(4)}, "disk-b": {Bytes, Known(4)},
			"wire": {Bytes, Known(4)},
		},
		Workers: map[string]WorkerResources{
			"a": {CPU: []string{"cpu-a"}, Read: []string{"disk"}},
			"b": {CPU: []string{"cpu-b"}, Read: []string{"disk"}},
		},
		Routes: map[Route][]string{{"a", "b"}: {"wire"}, {"b", "a"}: {"wire"}},
	}
}

func workerWork(id string, cpu, read float64) WorkerWork {
	return WorkerWork{Worker: id, CPUSeconds: Known(cpu), ReadBytes: Known(read)}
}

func estimate(t *testing.T, topology Topology, regions ...Region) ResourceBound {
	t.Helper()
	bound, err := EstimateResourceBound(context.Background(), topology, regions)
	require.NoError(t, err)
	return bound
}

func TestResourceBoundSharedAndIndependentCapacity(t *testing.T) {
	topology := twoWorkerTopology()
	local := Region{ID: 0, Workers: []WorkerWork{workerWork("a", 140, 160)}}
	parallel := Region{ID: 0, Workers: []WorkerWork{workerWork("a", 70, 80), workerWork("b", 70, 80)}}
	single := estimate(t, topology, local)
	shared := estimate(t, topology, parallel)
	require.EqualValues(t, 40, single.FloorSeconds)
	require.Equal(t, single.FloorSeconds, shared.FloorSeconds, "CN count cannot multiply a shared disk")
	require.EqualValues(t, 160, shared.Groups["disk"].Work)
	require.EqualValues(t, 5, shared.Groups["cpu-a"].Seconds.Value)

	// Only the physical resource membership changes, not the plan/workload.
	topology.Workers["b"] = WorkerResources{CPU: []string{"cpu-b"}, Read: []string{"disk-b"}}
	independent := estimate(t, topology, parallel)
	require.EqualValues(t, 20, independent.FloorSeconds)
	require.EqualValues(t, 80, independent.Groups["disk"].Work)
	require.EqualValues(t, 80, independent.Groups["disk-b"].Work)

	// A shared host CPU cap is different from worker quotas.
	topology.Groups["host"] = CapacityGroup{CoreSeconds, Known(6)}
	for _, id := range []string{"a", "b"} {
		worker := topology.Workers[id]
		worker.CPU = append(worker.CPU, "host")
		topology.Workers[id] = worker
	}
	sharedCPU := estimate(t, topology, parallel)
	require.EqualValues(t, 140.0/6, sharedCPU.FloorSeconds)
}

func TestResourceBoundSharedReadAndExchangePath(t *testing.T) {
	topology := twoWorkerTopology()
	// Both directions and object reads share a NIC. Repeated route membership
	// names the same resource once, but independent traffic still adds.
	worker := topology.Workers["a"]
	worker.Read = []string{"disk", "wire", "wire"}
	topology.Workers["a"] = worker
	topology.Routes[Route{"a", "b"}] = []string{"wire", "wire"}
	bound := estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{workerWork("a", 0, 80)},
		Exchanges: []ExchangeWork{transfer("a", "b", 30), transfer("b", "a", 10)}})
	require.EqualValues(t, 120, bound.Groups["wire"].Work)
	require.EqualValues(t, 30, bound.FloorSeconds)
}

func TestResourceBoundBlockingAndOverlappingRegions(t *testing.T) {
	topology := twoWorkerTopology()
	a := Region{ID: 1, Workers: []WorkerWork{workerWork("a", 0, 80)}}
	b := Region{ID: 2, Workers: []WorkerWork{workerWork("b", 280, 0)}}
	require.EqualValues(t, 20, estimate(t, topology, a, b).FloorSeconds)
	b.After = []int{1}
	blocked := estimate(t, topology, a, b)
	require.EqualValues(t, 20, blocked.ResourceSeconds)
	require.EqualValues(t, 40, blocked.CriticalPathSeconds)
	require.EqualValues(t, 40, blocked.FloorSeconds)
	// Even independent regions cannot both spend the full shared disk rate.
	b.After = nil
	b.Workers = []WorkerWork{workerWork("b", 0, 80)}
	shared := estimate(t, topology, a, b)
	require.EqualValues(t, 40, shared.ResourceSeconds)
	require.EqualValues(t, 20, shared.CriticalPathSeconds)
}

func TestResourceBoundUnknownAndInvalidInputs(t *testing.T) {
	topology := twoWorkerTopology()
	topology.Groups["disk"] = CapacityGroup{Unit: Bytes} // no measured rate
	delete(topology.Routes, Route{"b", "a"})
	bound := estimate(t, topology, Region{ID: 0,
		Workers:   []WorkerWork{workerWork("a", 140, 80), {Worker: "b", CPUSeconds: Known(0)}},
		Exchanges: []ExchangeWork{transfer("b", "a", 20)}})
	require.EqualValues(t, 10, bound.FloorSeconds, "known components remain visible")
	require.EqualValues(t, 80, bound.Groups["disk"].Work)
	require.False(t, bound.Groups["disk"].Seconds.Known)
	require.Equal(t, []string{"b read work", "b->a path", "capacity disk"}, bound.Unknown)
	// Known zero work does not require an otherwise unknown path or rate.
	require.Empty(t, estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{workerWork("a", 0, 0)}}).Unknown)

	for _, regions := range [][]Region{
		{{ID: 0, After: []int{0}}},
		{{ID: 0}, {ID: 0}},
		{{ID: 0, Workers: []WorkerWork{workerWork("a", -1, 0)}}},
		{{ID: 0, Workers: []WorkerWork{workerWork("a", math.Inf(1), 0)}}},
	} {
		_, err := EstimateResourceBound(context.Background(), topology, regions)
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := EstimateResourceBound(ctx, topology, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResourceBoundUsesPhysicalTopologyForAlternativeReview(t *testing.T) {
	topology := twoWorkerTopology()
	local := []Region{{ID: 0, Workers: []WorkerWork{workerWork("a", 140, 160)}}}
	distributed := []Region{
		{ID: 0, Workers: []WorkerWork{workerWork("a", 70, 80), workerWork("b", 70, 80)}},
		{ID: 1, After: []int{0}, Exchanges: []ExchangeWork{transfer("a", "b", 20)}},
	}
	// A known blocking exchange after the scan costs five seconds. There is
	// no theoretical scan speedup on a shared disk to pay for that exchange.
	require.EqualValues(t, 40, estimate(t, topology, local...).FloorSeconds)
	require.EqualValues(t, 45, estimate(t, topology, distributed...).FloorSeconds)
	topology.Workers["b"] = WorkerResources{CPU: []string{"cpu-b"}, Read: []string{"disk-b"}}
	require.EqualValues(t, 25, estimate(t, topology, distributed...).FloorSeconds)
	// An independent but slow network can again make the distributed layout
	// uncompetitive; the topology decides rather than the number of CNs.
	topology.Groups["wire"] = CapacityGroup{Bytes, Known(0.5)}
	require.EqualValues(t, 60, estimate(t, topology, distributed...).FloorSeconds)
}

func TestResourceBoundSeparatesStageLanesFromHostCapacity(t *testing.T) {
	topology := twoWorkerTopology()
	// Two stages overlap on a 14-core CN. The serial final stage cannot
	// use its idle cores, while both stages still share the host's budget.
	parallel := workerWork("a", 140, 0)
	parallel.MaxCPULanes = 14
	serial := workerWork("a", 30, 0)
	serial.MaxCPULanes = 1
	bound := estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{parallel, serial}})
	require.EqualValues(t, 170.0/14, bound.ResourceSeconds)
	require.EqualValues(t, 30, bound.LaneSeconds)
	require.EqualValues(t, 30, bound.FloorSeconds)
	// Moving the serial stage onto another CN does not increase its lane cap.
	serial.Worker = "b"
	bound = estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{parallel, serial}})
	require.EqualValues(t, 10, bound.ResourceSeconds)
	require.EqualValues(t, 30, bound.FloorSeconds)
	// A blocking predecessor extends the critical path, unlike overlapping
	// work, and widening an actual stage can reduce the floor.
	bound = estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{parallel}},
		Region{ID: 1, After: []int{0}, Workers: []WorkerWork{serial}})
	require.EqualValues(t, 40, bound.FloorSeconds)
	serial.MaxCPULanes = 3
	bound = estimate(t, topology, Region{ID: 0, Workers: []WorkerWork{parallel}},
		Region{ID: 1, After: []int{0}, Workers: []WorkerWork{serial}})
	require.EqualValues(t, 20, bound.FloorSeconds)
	serial.MaxCPULanes = -1
	_, err := EstimateResourceBound(context.Background(), topology, []Region{{ID: 0, Workers: []WorkerWork{serial}}})
	require.Error(t, err)
}

func TestResourceBoundSeparatesSenderFromSharedLink(t *testing.T) {
	topology := twoWorkerTopology()
	topology.Workers["c"] = WorkerResources{}
	topology.Groups["sender-a"] = CapacityGroup{Bytes, Known(1)}
	topology.Groups["sender-a2"] = CapacityGroup{Bytes, Known(1)}
	topology.Routes[Route{"a", "c"}] = []string{"wire"}
	// One sender serves two directions sequentially, even though each hop
	// uses a faster shared link. A repeated group membership is charged once.
	topology.Routes[Route{"a", "b"}] = []string{"wire", "sender-a"}
	x := transfer("a", "b", 20)
	y := transfer("a", "c", 20)
	x.SenderGroup, y.SenderGroup = "sender-a", "sender-a"
	r := Region{ID: 0, Exchanges: []ExchangeWork{x, y}}
	bound := estimate(t, topology, r)
	require.EqualValues(t, 40, bound.Groups["sender-a"].Work)
	require.EqualValues(t, 10, bound.Groups["wire"].Seconds.Value)
	require.EqualValues(t, 40, bound.FloorSeconds)

	// The same wire still carries 40 bytes when two independent senders
	// replace the serial sender. Only the candidate's sender limit changes.
	r.Exchanges[1].SenderGroup = "sender-a2"
	require.EqualValues(t, 20, estimate(t, topology, r).FloorSeconds)

	// A sender rate does not prove the corresponding physical link path.
	delete(topology.Routes, Route{"a", "c"})
	bound = estimate(t, topology, r)
	require.Equal(t, []string{"a->c path"}, bound.Unknown)
	require.EqualValues(t, 20, bound.Groups["sender-a2"].Seconds.Value)
	topology.Groups["sender-a2"] = CapacityGroup{Unit: Bytes}
	bound = estimate(t, topology, r)
	require.Equal(t, []string{"a->c path", "capacity sender-a2"}, bound.Unknown)
}
