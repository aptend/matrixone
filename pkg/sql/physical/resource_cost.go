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

// Package physical contains query-local physical planning primitives. The
// resource model is observational; it does not yet select executable plans.
package physical

import (
	"context"
	"fmt"
	"math"
	"sort"
)

type WorkUnit uint8

const (
	CoreSeconds WorkUnit = iota + 1
	Bytes
)

// Quantity distinguishes absent evidence from a known zero amount. A capacity
// uses the same units per second and must be positive when known.
type Quantity struct {
	Value float64
	Known bool
}

func Known(value float64) Quantity { return Quantity{Value: value, Known: true} }

type CapacityGroup struct {
	Unit WorkUnit
	Rate Quantity
}

// A workload consumes capacity on every bottleneck along its path. A CPU
// group may be a CN quota or host ceiling; a byte group may be a disk,
// storage service or NIC shared with an exchange route.
type WorkerResources struct {
	CPU  []string
	Read []string
}

type Route struct{ From, To string }

// Topology is an immutable query snapshot. Missing topology is not an
// independent resource of unlimited capacity.
type Topology struct {
	Groups  map[string]CapacityGroup
	Workers map[string]WorkerResources
	Routes  map[Route][]string
}

type WorkerWork struct {
	Worker     string
	CPUSeconds Quantity
	ReadBytes  Quantity
	// MaxCPULanes is an upper bound on simultaneous CPU-active lanes for
	// this work item, independent of the host/CN quota. Zero means the
	// caller supplied aggregate work without a separate stage lane bound.
	// Distinct constrained stage work must be submitted as separate items.
	MaxCPULanes int
}

type ExchangeWork struct {
	Route Route
	Bytes Quantity
	// SenderGroup is an optional candidate-specific sender capacity group in
	// Topology.Groups. All remote hops sharing one serial sender use the
	// same group, while the real route groups still charge the shared link.
	// Supply a group with an unknown rate when the sender restriction is
	// modeled but uncalibrated; empty means no separate sender constraint.
	SenderGroup string
}

// A region groups streaming/overlappable work. After names only genuine
// blocking predecessors, which must occur earlier in the input. Work on
// repeated/shared resources adds within and across regions.
type Region struct {
	ID        int
	After     []int
	Workers   []WorkerWork
	Exchanges []ExchangeWork
}

type GroupCost struct {
	Work    float64
	Seconds Quantity
}

// ResourceBound is a lower bound under the supplied work/rate model, not an
// elapsed prediction. Unknown identifies unmodeled demands or capacities;
// a known floor remains useful even when some inputs are unknown.
type ResourceBound struct {
	Groups              map[string]GroupCost
	ResourceSeconds     float64
	LaneSeconds         float64
	CriticalPathSeconds float64
	FloorSeconds        float64
	Unknown             []string
}

func finiteNonnegative(v float64) bool { return v >= 0 && !math.IsInf(v, 0) && !math.IsNaN(v) }

// EstimateResourceBound consumes legal, topologically ordered physical
// regions. It neither creates new alternatives nor reserves runtime capacity.
func EstimateResourceBound(ctx context.Context, topology Topology, regions []Region) (ResourceBound, error) {
	if err := ctx.Err(); err != nil {
		return ResourceBound{}, err
	}
	result := ResourceBound{Groups: make(map[string]GroupCost)}
	unknown := make(map[string]struct{})
	markUnknown := func(s string) { unknown[s] = struct{}{} }
	path := make(map[int]float64, len(regions))
	for _, region := range regions {
		if err := ctx.Err(); err != nil {
			return ResourceBound{}, err
		}
		if _, exists := path[region.ID]; exists || region.ID < 0 {
			return ResourceBound{}, fmt.Errorf("invalid or duplicate physical region %d", region.ID)
		}
		before := float64(0)
		for _, id := range region.After {
			value, exists := path[id]
			if !exists {
				return ResourceBound{}, fmt.Errorf("region %d has missing or forward blocking input %d", region.ID, id)
			}
			before = max(before, value)
		}
		work := make(map[string]float64)
		regionFloor := float64(0)
		charge := func(label string, units WorkUnit, amount Quantity, groups []string) error {
			if !amount.Known {
				markUnknown(label + " work")
				return nil
			}
			if !finiteNonnegative(amount.Value) {
				return fmt.Errorf("invalid %s work", label)
			}
			if amount.Value == 0 {
				return nil
			}
			if len(groups) == 0 {
				markUnknown(label + " path")
				return nil
			}
			seen := make(map[string]struct{}, len(groups))
			for _, id := range groups {
				if _, exists := seen[id]; exists {
					continue
				}
				seen[id] = struct{}{}
				group, exists := topology.Groups[id]
				if !exists || id == "" || group.Unit != units {
					return fmt.Errorf("invalid resource group %q for %s", id, label)
				}
				work[id] += amount.Value
				if !finiteNonnegative(work[id]) {
					return fmt.Errorf("resource group %q work overflow", id)
				}
			}
			return nil
		}
		for _, owner := range region.Workers {
			if err := ctx.Err(); err != nil {
				return ResourceBound{}, err
			}
			worker, exists := topology.Workers[owner.Worker]
			if !exists {
				markUnknown("worker " + owner.Worker)
			}
			if err := charge(owner.Worker+" CPU", CoreSeconds, owner.CPUSeconds, worker.CPU); err != nil {
				return ResourceBound{}, err
			}
			if owner.MaxCPULanes < 0 {
				return ResourceBound{}, fmt.Errorf("invalid lane bound for worker %q", owner.Worker)
			}
			if owner.MaxCPULanes > 0 && owner.CPUSeconds.Known {
				laneSeconds := owner.CPUSeconds.Value / float64(owner.MaxCPULanes)
				regionFloor = max(regionFloor, laneSeconds)
				result.LaneSeconds = max(result.LaneSeconds, laneSeconds)
			}
			if err := charge(owner.Worker+" read", Bytes, owner.ReadBytes, worker.Read); err != nil {
				return ResourceBound{}, err
			}
		}
		for _, exchange := range region.Exchanges {
			if err := ctx.Err(); err != nil {
				return ResourceBound{}, err
			}
			if exchange.Route.From == exchange.Route.To {
				return ResourceBound{}, fmt.Errorf("local exchanges must be accounted as local work")
			}
			label := exchange.Route.From + "->" + exchange.Route.To
			for _, id := range []string{exchange.Route.From, exchange.Route.To} {
				if _, ok := topology.Workers[id]; !ok {
					markUnknown("worker " + id)
				}
			}
			groups := topology.Routes[exchange.Route]
			if exchange.SenderGroup != "" {
				if len(groups) == 0 && exchange.Bytes.Known && exchange.Bytes.Value > 0 {
					// A known sender limit does not prove a network path.
					markUnknown(label + " path")
				}
				groups = append(append([]string(nil), groups...), exchange.SenderGroup)
			}
			if err := charge(label, Bytes, exchange.Bytes, groups); err != nil {
				return ResourceBound{}, err
			}
		}
		ids := make([]string, 0, len(work))
		for id := range work {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			group := topology.Groups[id]
			total := result.Groups[id]
			total.Work += work[id]
			if !finiteNonnegative(total.Work) {
				return ResourceBound{}, fmt.Errorf("resource group %q query work overflow", id)
			}
			if !group.Rate.Known {
				markUnknown("capacity " + id)
			} else {
				if group.Rate.Value <= 0 || !finiteNonnegative(group.Rate.Value) {
					return ResourceBound{}, fmt.Errorf("invalid capacity for resource group %q", id)
				}
				seconds := total.Work / group.Rate.Value
				if !finiteNonnegative(seconds) {
					return ResourceBound{}, fmt.Errorf("resource group %q cost overflow", id)
				}
				total.Seconds = Known(seconds)
				regionFloor = max(regionFloor, work[id]/group.Rate.Value)
				result.ResourceSeconds = max(result.ResourceSeconds, seconds)
			}
			result.Groups[id] = total
		}
		path[region.ID] = before + regionFloor
		if !finiteNonnegative(path[region.ID]) {
			return ResourceBound{}, fmt.Errorf("region %d critical path overflow", region.ID)
		}
		result.CriticalPathSeconds = max(result.CriticalPathSeconds, path[region.ID])
	}
	for key := range unknown {
		result.Unknown = append(result.Unknown, key)
	}
	sort.Strings(result.Unknown)
	result.FloorSeconds = max(result.ResourceSeconds, result.CriticalPathSeconds)
	return result, nil
}
