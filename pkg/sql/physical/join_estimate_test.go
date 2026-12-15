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

func TestPreferBuildDelivery(t *testing.T) {
	probe, build, resident, cap := Known(120), Known(40), Known(90), Known(100)
	require.True(t, PreferBuildDelivery(probe, build, resident, cap, 2))
	require.False(t, PreferBuildDelivery(probe, build, resident, cap, 3)) // equal traffic
	require.False(t, PreferBuildDelivery(probe, build, cap, cap, 2))
	require.False(t, PreferBuildDelivery(probe, Quantity{}, resident, cap, 2))
}

func TestJoinTrafficUsesExplicitDistributionUncertainty(t *testing.T) {
	topology := twoWorkerTopology()
	owners := []string{"a", "b"}
	p := InputVolume{Owners: owners, Bytes: Known(100)}
	b := InputVolume{Owners: owners, Bytes: Known(20)}
	ctx := context.Background()
	for _, tc := range []struct {
		choice JoinExchange
		want   TrafficEstimate
	}{
		{JoinExchange{Kind: BroadcastJoin, Owners: owners, BuildCollector: "a"}, TrafficEstimate{Known(20), Known(40), Known(30)}},
		{JoinExchange{Kind: GatherJoin, Owners: owners[:1]}, TrafficEstimate{Known(0), Known(120), Known(60)}},
		{JoinExchange{Kind: RepartitionJoin, Owners: owners}, TrafficEstimate{Known(0), Known(120), Known(60)}},
		{JoinExchange{Kind: RepartitionJoin, Owners: owners,
			ProbeShares: ByteShares{"a": {"a": 1}, "b": {"b": 1}},
			BuildShares: ByteShares{"a": {"a": 0.75, "b": 0.25}, "b": {"a": 1}}},
			TrafficEstimate{Known(5), Known(20), Known(12.5)}},
	} {
		got, err := EstimateJoinTraffic(ctx, topology, p, b, tc.choice)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	// A known distribution on one source is preserved, not overwritten by
	// the uniform scenario. The other source remains unproved.
	choice := JoinExchange{Kind: RepartitionJoin, Owners: owners,
		ProbeShares: ByteShares{"a": {"a": 1}}}
	got, err := EstimateJoinTraffic(ctx, topology, p, b, choice)
	require.NoError(t, err)
	require.Equal(t, TrafficEstimate{Known(0), Known(120), Known(35)}, got)
	require.Len(t, choice.ProbeShares, 1)
}

func TestJoinTrafficAccountsForSourceOutsideTargetAndUnknownBytes(t *testing.T) {
	topology := twoWorkerTopology()
	topology.Workers["c"] = WorkerResources{}
	ctx := context.Background()
	owners := []string{"a", "b"}
	probe := InputVolume{Owners: owners}
	build := InputVolume{Owners: []string{"c"}, Bytes: Known(20)}
	// Unknown probe bytes need not be moved by broadcast; the external
	// collector replicates the complete build to both targets.
	got, err := EstimateJoinTraffic(ctx, topology, probe, build,
		JoinExchange{Kind: BroadcastJoin, Owners: owners, BuildCollector: "c"})
	require.NoError(t, err)
	require.Equal(t, TrafficEstimate{Known(40), Known(40), Known(40)}, got)
	probe.Bytes = Known(0)
	got, err = EstimateJoinTraffic(ctx, topology, probe, build,
		JoinExchange{Kind: RepartitionJoin, Owners: owners})
	require.NoError(t, err)
	require.Equal(t, TrafficEstimate{Known(20), Known(20), Known(20)}, got)
	build.Bytes = Quantity{}
	got, err = EstimateJoinTraffic(ctx, topology, probe, build, JoinExchange{Kind: GatherJoin, Owners: []string{"c"}})
	require.NoError(t, err)
	require.Equal(t, TrafficEstimate{Known(0), Known(0), Known(0)}, got)
	build.Bytes = Known(math.MaxFloat64)
	_, err = EstimateJoinTraffic(ctx, topology, probe, build, JoinExchange{Kind: BroadcastJoin, Owners: owners, BuildCollector: "c"})
	require.Error(t, err)
}
