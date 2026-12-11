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
)

// MemoryEnvelope is a caller-supplied planning estimate of concurrent peak
// demand at one owner, including other work in the candidate. It is checked
// against a snapshot, never acquired as a runtime grant.
type MemoryEnvelope struct {
	Worker         string
	PeakBytes      Quantity
	AvailableBytes Quantity
}

// Alternative contains only query-local evidence. Legal must come from the
// owner of physical properties and execution capabilities, not the cost model.
// ElapsedUpper is a separately calibrated elapsed estimate covering all costs
// under the same work/rate assumptions as Regions. A resource floor alone
// cannot supply it; leave it unknown until such evidence exists.
type Alternative struct {
	Name         string
	Legal        bool
	LegalReason  string
	Regions      []Region
	Memory       []MemoryEnvelope
	ElapsedUpper Quantity
}

type ReviewReason string

const (
	ReviewReference       ReviewReason = "legacy-reference"
	ReviewIllegal         ReviewReason = "illegal"
	ReviewMemoryUnknown   ReviewReason = "memory-unknown"
	ReviewMemoryExceeded  ReviewReason = "memory-exceeded"
	ReviewCostUnknown     ReviewReason = "cost-incomplete"
	ReviewUpperUnknown    ReviewReason = "elapsed-upper-unknown"
	ReviewNotProvenFaster ReviewReason = "not-proven-faster"
	ReviewEligible        ReviewReason = "eligible"
)

type AlternativeReview struct {
	Name         string
	Reason       ReviewReason
	Detail       string
	MemoryIssue  ReviewReason // For legal candidates, empty means complete and feasible.
	MemoryOwner  string       // Owner associated with the memory issue.
	Bound        ResourceBound
	ElapsedUpper Quantity
}

type AlternativeDecision struct {
	Selected string
	Reviews  []AlternativeReview
}

// ReviewAlternatives compares at most four alternatives on one immutable
// topology. The first is the caller's legal legacy reference. An alternative
// can replace it only when the complete calibrated upper estimate is below
// the reference floor and capacity is known to fit. This conservative shadow
// decision does not construct, mutate, admit, or execute a plan.
func ReviewAlternatives(ctx context.Context, topology Topology, alternatives []Alternative) (AlternativeDecision, error) {
	if err := ctx.Err(); err != nil {
		return AlternativeDecision{}, err
	}
	if len(alternatives) == 0 || len(alternatives) > 4 || !alternatives[0].Legal {
		return AlternativeDecision{}, fmt.Errorf("expected one legal reference and at most three alternatives")
	}
	decision := AlternativeDecision{Selected: alternatives[0].Name, Reviews: make([]AlternativeReview, 0, len(alternatives))}
	names := make(map[string]struct{}, len(alternatives))
	best := Quantity{}
	for i, a := range alternatives {
		if err := ctx.Err(); err != nil {
			return AlternativeDecision{}, err
		}
		if _, exists := names[a.Name]; exists || a.Name == "" {
			return AlternativeDecision{}, fmt.Errorf("invalid or duplicate alternative %q", a.Name)
		}
		names[a.Name] = struct{}{}
		r := AlternativeReview{Name: a.Name, ElapsedUpper: a.ElapsedUpper}
		if !a.Legal {
			if a.LegalReason == "" {
				return AlternativeDecision{}, fmt.Errorf("alternative %q has no legality reason", a.Name)
			}
			r.Reason, r.Detail = ReviewIllegal, a.LegalReason
			decision.Reviews = append(decision.Reviews, r)
			continue
		}
		if len(a.Regions) == 0 {
			return AlternativeDecision{}, fmt.Errorf("alternative %q has no resource regions", a.Name)
		}
		bound, err := EstimateResourceBound(ctx, topology, a.Regions)
		if err != nil {
			return AlternativeDecision{}, fmt.Errorf("alternative %q: %w", a.Name, err)
		}
		r.Bound = bound
		if a.ElapsedUpper.Known && (!finiteNonnegative(a.ElapsedUpper.Value) || a.ElapsedUpper.Value < bound.FloorSeconds) {
			return AlternativeDecision{}, fmt.Errorf("alternative %q has an invalid elapsed upper estimate", a.Name)
		}
		memoryReason, detail, err := reviewMemory(topology, a)
		if err != nil {
			return AlternativeDecision{}, err
		}
		r.MemoryIssue, r.MemoryOwner = memoryReason, detail
		if i == 0 {
			r.Reason = ReviewReference
		} else {
			reference := decision.Reviews[0].Bound
			switch {
			case memoryReason != "":
				r.Reason, r.Detail = memoryReason, detail
			case len(bound.Unknown) != 0 || len(reference.Unknown) != 0:
				r.Reason = ReviewCostUnknown
			case !a.ElapsedUpper.Known:
				r.Reason = ReviewUpperUnknown
			case a.ElapsedUpper.Value >= reference.FloorSeconds:
				r.Reason = ReviewNotProvenFaster
			default:
				r.Reason = ReviewEligible
				if !best.Known || a.ElapsedUpper.Value < best.Value {
					decision.Selected, best = a.Name, a.ElapsedUpper
				}
			}
		}
		decision.Reviews = append(decision.Reviews, r)
	}
	return decision, nil
}

func reviewMemory(topology Topology, a Alternative) (ReviewReason, string, error) {
	seen := make(map[string]struct{}, len(a.Memory))
	var unknown, exceeded string
	for _, m := range a.Memory {
		if err := validateOwner(topology, seen, m.Worker); err != nil {
			return "", "", fmt.Errorf("alternative %q memory: %w", a.Name, err)
		}
		if (m.PeakBytes.Known && !finiteNonnegative(m.PeakBytes.Value)) ||
			(m.AvailableBytes.Known && !finiteNonnegative(m.AvailableBytes.Value)) {
			return "", "", fmt.Errorf("alternative %q has invalid memory envelope for %q", a.Name, m.Worker)
		}
		if !m.PeakBytes.Known || !m.AvailableBytes.Known {
			if unknown == "" {
				unknown = m.Worker
			}
		} else if m.PeakBytes.Value > m.AvailableBytes.Value && exceeded == "" {
			exceeded = m.Worker
		}
	}
	check := func(worker string) {
		if _, ok := seen[worker]; !ok && unknown == "" {
			unknown = worker
		}
	}
	for _, region := range a.Regions {
		for _, w := range region.Workers {
			check(w.Worker)
		}
		for _, x := range region.Exchanges {
			check(x.Route.From)
			check(x.Route.To)
		}
	}
	if exceeded != "" {
		return ReviewMemoryExceeded, exceeded, nil
	}
	if unknown != "" || len(a.Memory) == 0 {
		return ReviewMemoryUnknown, unknown, nil
	}
	return "", "", nil
}
