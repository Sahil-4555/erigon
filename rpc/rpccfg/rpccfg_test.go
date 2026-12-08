// Copyright 2026 The Erigon Authors
// This file is part of Erigon.
//
// Erigon is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// Erigon is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with Erigon. If not, see <http://www.gnu.org/licenses/>.

package rpccfg

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common/estimate"
)

// The default follows reth's max(cores-2, 2), but gives one slot per 2 GiB of memory at most.
func TestDefaultTraceConcurrency(t *testing.T) {
	const gib = 1 << 30
	for _, c := range []struct {
		procs  int
		memory uint64
		want   int
	}{
		{procs: 1, memory: 16 * gib, want: 2},
		{procs: 8, memory: 16 * gib, want: 6},
		{procs: 64, memory: 16 * gib, want: 8},
		{procs: 64, memory: 64 * gib, want: 32},
		{procs: 8, memory: 1 * gib, want: 1},
		{procs: 64, memory: 0, want: 62},
	} {
		require.Equal(t, c.want, traceConcurrency(c.procs, c.memory), "%d procs, %d bytes", c.procs, c.memory)
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(64))
	require.Equal(t, traceConcurrency(64, estimate.TotalMemory()), DefaultTraceConcurrency())
}
