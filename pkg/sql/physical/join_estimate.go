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
	"fmt"
	"math"
	"slices"
)

// InputVolume is the estimated total payload of disjoint fragments on
// possible source owners. It deliberately does not carry inferred shares.
type InputVolume struct {
	Owners []string
	Bytes  Quantity
}

// TrafficEstimate describes network payload conditional on the supplied
// volume estimates. The interval covers the possible source distributions
// and missing target shares, not row-count uncertainty or wire overhead.
// Uniform is a separate, explicit equal-source/equal-missing-target scenario.
type TrafficEstimate struct {
	Minimum Quantity
	Maximum Quantity
	Uniform Quantity
}

// PreferBuildDelivery compares the two legal routes for a complete build
// produced on a probe owner. A gather moves the other probes to that owner;
// broadcast sends one copy of the build to each other owner, not each lane.
// Equal probe shares are an estimate, not an asserted partition property.
// Charge the declared build width against even the dense probe estimate.
func PreferBuildDelivery(probeDense, buildDeclared, resident, budget Quantity, owners int) bool {
	if owners < 2 {
		return false
	}
	for _, q := range []Quantity{probeDense, buildDeclared, resident, budget} {
		if !q.Known || !finiteNonnegative(q.Value) {
			return false
		}
	}
	// Both sides have the same (owners-1) remote destinations/sources.
	return resident.Value < budget.Value && buildDeclared.Value < probeDense.Value/float64(owners)
}

func EstimateJoinTraffic(ctx context.Context, topology Topology, probe, build InputVolume, choice JoinExchange) (TrafficEstimate, error) {
	if err := ctx.Err(); err != nil {
		return TrafficEstimate{}, err
	}
	p, err := uniformInput(probe)
	if err != nil {
		return TrafficEstimate{}, err
	}
	b, err := uniformInput(build)
	if err != nil {
		return TrafficEstimate{}, err
	}
	// Validate with the existing delivery kernel. Fill only missing source
	// shares for the explicit comparison scenario; never replace a supplied
	// distribution proof or mutate the caller's maps.
	scenario := choice
	if choice.Kind == RepartitionJoin {
		scenario.ProbeShares = uniformMissingShares(probe.Owners, choice.Owners, choice.ProbeShares)
		scenario.BuildShares = uniformMissingShares(build.Owners, choice.Owners, choice.BuildShares)
	}
	demand, err := EstimateJoinExchange(ctx, topology, p, b, scenario)
	if err != nil {
		return TrafficEstimate{}, err
	}
	loP, hiP := inputRemoteMultipliers(probe.Owners, choice, false)
	loB, hiB := inputRemoteMultipliers(build.Owners, choice, true)
	lo, err := addPayload(scalePayload(probe.Bytes, loP), scalePayload(build.Bytes, loB))
	if err != nil {
		return TrafficEstimate{}, err
	}
	hi, err := addPayload(scalePayload(probe.Bytes, hiP), scalePayload(build.Bytes, hiB))
	if err != nil {
		return TrafficEstimate{}, err
	}
	uniform := Known(0)
	for _, side := range []InputDelivery{demand.Probe, demand.Build} {
		for _, work := range side.Remote {
			uniform, err = addPayload(uniform, work.Bytes)
			if err != nil {
				return TrafficEstimate{}, err
			}
		}
	}
	return TrafficEstimate{Minimum: lo, Maximum: hi, Uniform: uniform}, nil
}

func uniformInput(input InputVolume) ([]OwnerPayload, error) {
	if input.Bytes.Known && !finiteNonnegative(input.Bytes.Value) {
		return nil, fmt.Errorf("invalid input volume")
	}
	if len(input.Owners) == 0 {
		if !input.Bytes.Known || input.Bytes.Value != 0 {
			return nil, fmt.Errorf("nonempty or unknown volume has no source owners")
		}
		return nil, nil
	}
	out := make([]OwnerPayload, len(input.Owners))
	for i, owner := range input.Owners {
		out[i] = OwnerPayload{Worker: owner, Bytes: scalePayload(input.Bytes, 1/float64(len(input.Owners)))}
	}
	return out, nil
}

func uniformMissingShares(sources, targets []string, supplied ByteShares) ByteShares {
	out := make(ByteShares, len(sources)+len(supplied))
	for source, shares := range supplied {
		out[source] = shares
	}
	for _, source := range sources {
		if _, exists := out[source]; exists {
			continue
		}
		sh := make(map[string]float64, len(targets))
		for _, target := range targets {
			sh[target] = 1 / float64(len(targets))
		}
		out[source] = sh
	}
	return out
}

// For an unknown allocation of a fixed total volume, the extrema are the
// smallest/largest per-source transfer multipliers. No enumeration of source
// allocations is needed. The existing kernel has validated the owner sets.
func inputRemoteMultipliers(sources []string, choice JoinExchange, build bool) (float64, float64) {
	if len(sources) == 0 || (choice.Kind == BroadcastJoin && !build) {
		return 0, 0
	}
	lo, hi := math.Inf(1), float64(0)
	for _, source := range sources {
		var a, b float64
		switch choice.Kind {
		case GatherJoin:
			if source != choice.Owners[0] {
				a, b = 1, 1
			}
		case BroadcastJoin:
			// All build fragments first pass through the collector. The
			// complete build then goes once to each remote probe owner.
			copies := len(choice.Owners)
			if slices.Contains(choice.Owners, choice.BuildCollector) {
				copies--
			}
			if source != choice.BuildCollector {
				copies++
			}
			a, b = float64(copies), float64(copies)
		case RepartitionJoin:
			shares := choice.ProbeShares
			if build {
				shares = choice.BuildShares
			}
			local := slices.Contains(choice.Owners, source)
			switch {
			case !local:
				a, b = 1, 1
			case len(choice.Owners) == 1:
				a, b = 0, 0
			default:
				if sh, ok := shares[source]; ok {
					a = max(0, 1-sh[source])
					b = a
				} else {
					a, b = 0, 1
				}
			}
		}
		lo, hi = min(lo, a), max(hi, b)
	}
	return lo, hi
}

func scalePayload(q Quantity, factor float64) Quantity {
	if factor == 0 {
		return Known(0)
	}
	if !q.Known {
		return Quantity{}
	}
	return Known(q.Value * factor)
}

func addPayload(a, b Quantity) (Quantity, error) {
	if (a.Known && !finiteNonnegative(a.Value)) || (b.Known && !finiteNonnegative(b.Value)) {
		return Quantity{}, fmt.Errorf("invalid or overflowing exchange estimate")
	}
	if !a.Known || !b.Known {
		return Quantity{}, nil
	}
	if !finiteNonnegative(a.Value + b.Value) {
		return Quantity{}, fmt.Errorf("exchange estimate overflow")
	}
	return Known(a.Value + b.Value), nil
}
