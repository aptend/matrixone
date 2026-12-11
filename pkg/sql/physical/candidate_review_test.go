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
	"testing"

	"github.com/stretchr/testify/require"
)

func candidate(name string, work, elapsedUpper float64) Alternative {
	return Alternative{Name: name, Legal: true,
		Regions:      []Region{{ID: 0, Workers: []WorkerWork{workerWork("a", work, 0)}}},
		Memory:       []MemoryEnvelope{{Worker: "a", PeakBytes: Known(20), AvailableBytes: Known(100)}},
		ElapsedUpper: Known(elapsedUpper)}
}

func TestAlternativeReviewSeparatesLegalityCapacityAndCost(t *testing.T) {
	topology := twoWorkerTopology()
	legacy := candidate("legacy", 560, 50) // floor 40s
	fast := candidate("fast", 280, 30)
	tooLarge := candidate("large-build", 140, 20)
	tooLarge.Memory[0].PeakBytes = Known(101)
	illegal := Alternative{Name: "invalid-partition", LegalReason: "incompatible bucket ownership"}
	decision, err := ReviewAlternatives(context.Background(), topology, []Alternative{legacy, fast, tooLarge, illegal})
	require.NoError(t, err)
	require.Equal(t, fast.Name, decision.Selected)
	require.EqualValues(t, 40, decision.Reviews[0].Bound.FloorSeconds)
	require.Equal(t, ReviewEligible, decision.Reviews[1].Reason)
	require.Equal(t, ReviewMemoryExceeded, decision.Reviews[2].Reason)
	require.Equal(t, "a", decision.Reviews[2].Detail)
	require.Equal(t, ReviewIllegal, decision.Reviews[3].Reason)
	require.Equal(t, illegal.LegalReason, decision.Reviews[3].Detail)
}

func TestAlternativeReviewRetainsReferenceOnUncertainty(t *testing.T) {
	topology := twoWorkerTopology()
	legacy := candidate("legacy", 560, 50)
	for _, tc := range []struct {
		name   string
		mutate func(*Alternative, *Alternative)
		want   ReviewReason
	}{
		{"memory", func(_, a *Alternative) { a.Memory[0].AvailableBytes = Quantity{} }, ReviewMemoryUnknown},
		{"candidate-work", func(_, a *Alternative) { a.Regions[0].Workers[0].CPUSeconds = Quantity{} }, ReviewCostUnknown},
		{"legacy-work", func(l, _ *Alternative) { l.Regions[0].Workers[0].ReadBytes = Quantity{} }, ReviewCostUnknown},
		{"no-calibration", func(_, a *Alternative) { a.ElapsedUpper = Quantity{} }, ReviewUpperUnknown},
		{"overlap", func(_, a *Alternative) { a.ElapsedUpper = Known(40) }, ReviewNotProvenFaster},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := candidate(legacy.Name, 560, 50)
			a := candidate("low-floor", 280, 30)
			tc.mutate(&l, &a)
			d, err := ReviewAlternatives(context.Background(), topology, []Alternative{l, a})
			require.NoError(t, err)
			require.Equal(t, l.Name, d.Selected)
			require.Equal(t, tc.want, d.Reviews[1].Reason)
		})
	}
}

func TestAlternativeReviewRequiresEveryExchangeOwner(t *testing.T) {
	topology := twoWorkerTopology()
	legacy := candidate("legacy", 560, 50)
	alt := candidate("distributed", 140, 30)
	alt.Regions[0].Exchanges = []ExchangeWork{transfer("a", "b", 20)}
	d, err := ReviewAlternatives(context.Background(), topology, []Alternative{legacy, alt})
	require.NoError(t, err)
	require.Equal(t, legacy.Name, d.Selected)
	require.Equal(t, ReviewMemoryUnknown, d.Reviews[1].Reason)
	require.Equal(t, "b", d.Reviews[1].Detail)
	alt.Memory = append(alt.Memory, MemoryEnvelope{Worker: "b", PeakBytes: Known(20), AvailableBytes: Known(100)})
	d, err = ReviewAlternatives(context.Background(), topology, []Alternative{legacy, alt})
	require.NoError(t, err)
	require.Equal(t, alt.Name, d.Selected)
	// Equal qualifying cost retains the incoming candidate order.
	tie := alt
	tie.Name = "tie"
	d, err = ReviewAlternatives(context.Background(), topology, []Alternative{legacy, alt, tie})
	require.NoError(t, err)
	require.Equal(t, alt.Name, d.Selected)
}

func TestAlternativeReviewRejectsContradictoryInputs(t *testing.T) {
	topology := twoWorkerTopology()
	legacy := candidate("legacy", 560, 50)
	for _, a := range []Alternative{
		candidate("too-small-upper", 280, 1),
		candidate(legacy.Name, 280, 30),
		{Name: "no-work-proof", Legal: true},
		{Name: "no-legality-reason"},
	} {
		_, err := ReviewAlternatives(context.Background(), topology, []Alternative{legacy, a})
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := ReviewAlternatives(ctx, topology, []Alternative{legacy})
	require.ErrorIs(t, err, context.Canceled)
}
