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
)

// OwnerPayload describes disjoint input fragments, not replicated copies.
// Bytes is estimated or observed payload, in the same units for both sides.
// It excludes hash-table overhead and is not a memory admission bound.
// A complete empty input list means known empty; an unknown size must retain
// its source owner with an unknown Bytes quantity.
type OwnerPayload struct {
	Worker string
	Bytes  Quantity
}

type JoinExchangeKind uint8

const (
	GatherJoin JoinExchangeKind = iota + 1
	BroadcastJoin
	RepartitionJoin
)

// ByteShares specifies the fraction of each source's payload delivered to
// each target. A present source map is complete (omitted targets have zero
// share); an absent source map means unknown distribution. Identity routing
// may only be supplied after the caller proves the required bucket layout.
type ByteShares map[string]map[string]float64

// JoinExchange describes a caller-proven legal placement at a fixed join
// boundary. It does not choose a new scan placement or establish join-key
// compatibility. Owners are distinct actual receiving CNs, not lanes.
type JoinExchange struct {
	Kind           JoinExchangeKind
	Owners         []string
	BuildCollector string // Broadcast's existing gather-then-copy source.
	ProbeShares    ByteShares
	BuildShares    ByteShares
}

type InputDelivery struct {
	Delivered []OwnerPayload
	Remote    []ExchangeWork
}

type JoinExchangeDemand struct {
	Probe InputDelivery
	Build InputDelivery
}

// EstimateJoinExchange accounts for each actual remote hop. In particular,
// MO's broadcast build gathers fragments to a single source first; that
// gathering is not free just because the subsequent build is shared by lanes.
// CPU, disk, local copy, and hash state costs are independent inputs to the
// resource model. The result describes data work, not a plan selection.
func EstimateJoinExchange(ctx context.Context, topology Topology, probe, build []OwnerPayload, choice JoinExchange) (JoinExchangeDemand, error) {
	if err := ctx.Err(); err != nil {
		return JoinExchangeDemand{}, err
	}
	owners := make(map[string]struct{}, len(choice.Owners))
	for _, id := range choice.Owners {
		if err := validateOwner(topology, owners, id); err != nil {
			return JoinExchangeDemand{}, err
		}
	}
	if len(owners) == 0 {
		return JoinExchangeDemand{}, fmt.Errorf("join has no owners")
	}
	for _, input := range [][]OwnerPayload{probe, build} {
		seen := make(map[string]struct{}, len(input))
		for _, s := range input {
			if err := validateOwner(topology, seen, s.Worker); err != nil {
				return JoinExchangeDemand{}, err
			}
			if s.Bytes.Known && !finiteNonnegative(s.Bytes.Value) {
				return JoinExchangeDemand{}, fmt.Errorf("invalid payload at %q", s.Worker)
			}
		}
	}
	if choice.Kind != RepartitionJoin && (len(choice.ProbeShares) != 0 || len(choice.BuildShares) != 0) {
		return JoinExchangeDemand{}, fmt.Errorf("partition shares require repartition")
	}
	if choice.Kind != BroadcastJoin && choice.BuildCollector != "" {
		return JoinExchangeDemand{}, fmt.Errorf("collector requires broadcast")
	}
	var p, b InputDelivery
	var err error
	switch choice.Kind {
	case GatherJoin:
		if len(owners) != 1 {
			return JoinExchangeDemand{}, fmt.Errorf("gather requires one owner")
		}
		p, err = deliverPayload(ctx, probe, choice.Owners, false, nil)
		if err == nil {
			b, err = deliverPayload(ctx, build, choice.Owners, false, nil)
		}
	case BroadcastJoin:
		if _, ok := topology.Workers[choice.BuildCollector]; !ok || choice.BuildCollector == "" {
			return JoinExchangeDemand{}, fmt.Errorf("invalid build collector %q", choice.BuildCollector)
		}
		if len(probe) != len(owners) {
			return JoinExchangeDemand{}, fmt.Errorf("broadcast must retain probe owners")
		}
		for _, s := range probe {
			if _, ok := owners[s.Worker]; !ok {
				return JoinExchangeDemand{}, fmt.Errorf("broadcast would move probe owner %q", s.Worker)
			}
		}
		p.Delivered = append([]OwnerPayload(nil), probe...)
		var gathered InputDelivery
		gathered, err = deliverPayload(ctx, build, []string{choice.BuildCollector}, false, nil)
		if err == nil {
			b, err = deliverPayload(ctx, gathered.Delivered, choice.Owners, false, nil)
			b.Remote = append(gathered.Remote, b.Remote...)
		}
	case RepartitionJoin:
		if err := validateShares(probe, owners, choice.ProbeShares); err != nil {
			return JoinExchangeDemand{}, err
		}
		if err := validateShares(build, owners, choice.BuildShares); err != nil {
			return JoinExchangeDemand{}, err
		}
		p, err = deliverPayload(ctx, probe, choice.Owners, true, choice.ProbeShares)
		if err == nil {
			b, err = deliverPayload(ctx, build, choice.Owners, true, choice.BuildShares)
		}
	default:
		return JoinExchangeDemand{}, fmt.Errorf("invalid join exchange kind %d", choice.Kind)
	}
	if err != nil {
		return JoinExchangeDemand{}, err
	}
	return JoinExchangeDemand{Probe: p, Build: b}, nil
}

func validateOwner(topology Topology, seen map[string]struct{}, id string) error {
	if _, ok := topology.Workers[id]; !ok || id == "" {
		return fmt.Errorf("invalid worker %q", id)
	}
	if _, exists := seen[id]; exists {
		return fmt.Errorf("duplicate worker %q", id)
	}
	seen[id] = struct{}{}
	return nil
}

func validateShares(sources []OwnerPayload, owners map[string]struct{}, shares ByteShares) error {
	seen := make(map[string]struct{}, len(sources))
	for _, s := range sources {
		seen[s.Worker] = struct{}{}
	}
	for from, targets := range shares {
		if _, ok := seen[from]; !ok {
			return fmt.Errorf("partition shares for unknown source %q", from)
		}
		total := float64(0)
		for to, share := range targets {
			if _, ok := owners[to]; !ok || !finiteNonnegative(share) || share > 1 {
				return fmt.Errorf("invalid partition share %s->%s", from, to)
			}
			total += share
		}
		// Permit only floating-point rounding, not missing mass. A missing
		// source is unknown and therefore not validated as a zero distribution.
		if math.Abs(total-1) > 1e-9 {
			return fmt.Errorf("partition shares for %q do not sum to one", from)
		}
	}
	return nil
}

func deliverPayload(ctx context.Context, sources []OwnerPayload, targets []string, partitioned bool, shares ByteShares) (InputDelivery, error) {
	demand := InputDelivery{Delivered: make([]OwnerPayload, len(targets))}
	for i, target := range targets {
		demand.Delivered[i] = OwnerPayload{Worker: target, Bytes: Known(0)}
	}
	for _, s := range sources {
		for i, target := range targets {
			if err := ctx.Err(); err != nil {
				return InputDelivery{}, err
			}
			amount := s.Bytes
			if partitioned && len(targets) > 1 {
				if routes, known := shares[s.Worker]; known {
					share := routes[target]
					if share == 0 {
						amount = Known(0)
					} else if amount.Known {
						amount.Value *= share
					}
				} else if !amount.Known || amount.Value != 0 {
					amount = Quantity{}
				}
			}
			dst := &demand.Delivered[i].Bytes
			if dst.Known && amount.Known {
				dst.Value += amount.Value
				if !finiteNonnegative(dst.Value) {
					return InputDelivery{}, fmt.Errorf("payload overflow at %q", target)
				}
			} else {
				*dst = Quantity{}
			}
			if s.Worker != target && (!amount.Known || amount.Value != 0) {
				demand.Remote = append(demand.Remote, ExchangeWork{Route: Route{From: s.Worker, To: target}, Bytes: amount})
			}
		}
	}
	return demand, nil
}
