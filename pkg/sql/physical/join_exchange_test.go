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

func payload(owner string, bytes float64) OwnerPayload {
	return OwnerPayload{Worker: owner, Bytes: Known(bytes)}
}

func transfer(from, to string, bytes float64) ExchangeWork {
	return ExchangeWork{Route: Route{From: from, To: to}, Bytes: Known(bytes)}
}

func TestJoinExchangeChargesBothBroadcastHops(t *testing.T) {
	topology := twoWorkerTopology()
	probe := []OwnerPayload{payload("a", 140), payload("b", 60)}
	build := []OwnerPayload{payload("a", 20), payload("b", 30)}
	choice := JoinExchange{Kind: BroadcastJoin, Owners: []string{"a", "b"}, BuildCollector: "a"}
	demand, err := EstimateJoinExchange(context.Background(), topology, probe, build, choice)
	require.NoError(t, err)
	require.Equal(t, probe, demand.Probe.Delivered)
	require.Empty(t, demand.Probe.Remote)
	require.Equal(t, []OwnerPayload{payload("a", 50), payload("b", 50)}, demand.Build.Delivered)
	require.Equal(t, []ExchangeWork{transfer("b", "a", 30), transfer("a", "b", 50)}, demand.Build.Remote)
	// The gather and broadcast share the same wire; the estimate must charge
	// both despite the copy being shared by all probe lanes at the receiver.
	bound := estimate(t, topology, Region{ID: 0, Exchanges: demand.Build.Remote})
	require.EqualValues(t, 80, bound.Groups["wire"].Work)
	require.EqualValues(t, 20, bound.FloorSeconds)

	// A collector need not be a probe owner. No local-copy exemption applies
	// when both complete builds must be delivered from a third CN.
	topology.Workers["c"] = WorkerResources{}
	choice.BuildCollector = "c"
	demand, err = EstimateJoinExchange(context.Background(), topology, probe, build, choice)
	require.NoError(t, err)
	require.Equal(t, []ExchangeWork{transfer("a", "c", 20), transfer("b", "c", 30),
		transfer("c", "a", 50), transfer("c", "b", 50)}, demand.Build.Remote)
}

func TestJoinExchangeConservesPartitionedData(t *testing.T) {
	topology := twoWorkerTopology()
	probe := []OwnerPayload{payload("a", 100), payload("b", 60)}
	build := []OwnerPayload{payload("a", 20), payload("b", 30)}
	choice := JoinExchange{Kind: RepartitionJoin, Owners: []string{"a", "b"},
		ProbeShares: ByteShares{"a": {"a": 0.75, "b": 0.25}, "b": {"a": 1}},
		BuildShares: ByteShares{"a": {"a": 1}, "b": {"b": 1}}}
	demand, err := EstimateJoinExchange(context.Background(), topology, probe, build, choice)
	require.NoError(t, err)
	require.Equal(t, []OwnerPayload{payload("a", 135), payload("b", 25)}, demand.Probe.Delivered)
	require.Equal(t, []ExchangeWork{transfer("a", "b", 25), transfer("b", "a", 60)}, demand.Probe.Remote)
	// Identity shares represent an already proved layout, not an inference
	// from both inputs happening to be on the same CNs.
	require.Equal(t, build, demand.Build.Delivered)
	require.Empty(t, demand.Build.Remote)

	choice = JoinExchange{Kind: GatherJoin, Owners: []string{"b"}}
	demand, err = EstimateJoinExchange(context.Background(), topology, probe, build, choice)
	require.NoError(t, err)
	require.Equal(t, []OwnerPayload{payload("b", 160)}, demand.Probe.Delivered)
	require.Equal(t, []OwnerPayload{payload("b", 50)}, demand.Build.Delivered)
	require.Equal(t, []ExchangeWork{transfer("a", "b", 100)}, demand.Probe.Remote)
	require.Equal(t, []ExchangeWork{transfer("a", "b", 20)}, demand.Build.Remote)
}

func TestJoinExchangePreservesUnknownAndZero(t *testing.T) {
	topology := twoWorkerTopology()
	probe := []OwnerPayload{payload("a", 100), payload("b", 0)}
	build := []OwnerPayload{{Worker: "a"}}
	choice := JoinExchange{Kind: RepartitionJoin, Owners: []string{"a", "b"},
		BuildShares: ByteShares{"a": {"a": 1}}}
	demand, err := EstimateJoinExchange(context.Background(), topology, probe, build, choice)
	require.NoError(t, err)
	require.Equal(t, []OwnerPayload{{Worker: "a"}, {Worker: "b"}}, demand.Probe.Delivered)
	require.Equal(t, []ExchangeWork{{Route: Route{From: "a", To: "b"}}}, demand.Probe.Remote)
	require.Equal(t, []OwnerPayload{{Worker: "a"}, payload("b", 0)}, demand.Build.Delivered)
	require.Empty(t, demand.Build.Remote)
	bound := estimate(t, topology, Region{ID: 0, Exchanges: demand.Probe.Remote})
	require.Equal(t, []string{"a->b work"}, bound.Unknown)

	// An unknown gathered fragment makes the complete broadcast size unknown,
	// but the observed gather from the other owner is still charged.
	choice = JoinExchange{Kind: BroadcastJoin, Owners: []string{"a", "b"}, BuildCollector: "a"}
	demand, err = EstimateJoinExchange(context.Background(), topology, probe,
		[]OwnerPayload{{Worker: "a"}, payload("b", 10)}, choice)
	require.NoError(t, err)
	require.Equal(t, []OwnerPayload{{Worker: "a"}, {Worker: "b"}}, demand.Build.Delivered)
	bound = estimate(t, topology, Region{ID: 0, Exchanges: demand.Build.Remote})
	require.EqualValues(t, 10, bound.Groups["wire"].Work)
	require.Equal(t, []string{"a->b work"}, bound.Unknown)
}

func TestJoinExchangeRejectsInvalidInputs(t *testing.T) {
	topology := twoWorkerTopology()
	probe := []OwnerPayload{payload("a", 100), payload("b", 60)}
	for _, choice := range []JoinExchange{
		{Kind: GatherJoin, Owners: []string{"a", "b"}},
		{Kind: GatherJoin, Owners: []string{"unknown"}},
		{Kind: GatherJoin, Owners: []string{"a", "a"}},
		{Kind: BroadcastJoin, Owners: []string{"a"}, BuildCollector: "a"},
		{Kind: BroadcastJoin, Owners: []string{"a", "b"}, BuildCollector: "missing"},
		{Kind: RepartitionJoin, Owners: []string{"a", "b"}, ProbeShares: ByteShares{"a": {"b": 0.25}}},
		{Kind: RepartitionJoin, Owners: []string{"a", "b"}, ProbeShares: ByteShares{"a": {"b": math.Inf(1)}}},
		{Kind: RepartitionJoin, Owners: []string{"a", "b"}, ProbeShares: ByteShares{"a": {"c": 1}}},
	} {
		_, err := EstimateJoinExchange(context.Background(), topology, probe, nil, choice)
		require.Error(t, err, "%+v", choice)
	}
	choice := JoinExchange{Kind: GatherJoin, Owners: []string{"a"}}
	for _, invalid := range [][]OwnerPayload{
		{payload("a", -1)},
		{payload("a", math.NaN())},
		{payload("a", 1), payload("a", 1)},
		{payload("a", math.MaxFloat64), payload("b", math.MaxFloat64)},
	} {
		_, err := EstimateJoinExchange(context.Background(), topology, invalid, nil, choice)
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := EstimateJoinExchange(ctx, topology, nil, nil, choice)
	require.ErrorIs(t, err, context.Canceled)
}
