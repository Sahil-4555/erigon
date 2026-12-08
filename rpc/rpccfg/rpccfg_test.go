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
)

// The default follows reth's max(cores-2, 2): two slots on small boxes, the cores less two on larger ones.
func TestDefaultTraceConcurrency(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	require.Equal(t, 2, DefaultTraceConcurrency())
	runtime.GOMAXPROCS(8)
	require.Equal(t, 6, DefaultTraceConcurrency())
}
