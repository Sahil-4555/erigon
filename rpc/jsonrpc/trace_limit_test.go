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

package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/erigontech/erigon/common"
	"github.com/erigontech/erigon/common/crypto"
	"github.com/erigontech/erigon/common/hexutil"
	"github.com/erigontech/erigon/common/race"
	"github.com/erigontech/erigon/execution/chain"
	"github.com/erigontech/erigon/execution/execmodule/execmoduletester"
	"github.com/erigontech/erigon/execution/protocol/mdgas"
	"github.com/erigontech/erigon/execution/tests/blockgen"
	"github.com/erigontech/erigon/execution/tracing"
	"github.com/erigontech/erigon/execution/types"
	"github.com/erigontech/erigon/execution/types/accounts"
	"github.com/erigontech/erigon/execution/vm"
	"github.com/erigontech/erigon/execution/vm/program"
	"github.com/erigontech/erigon/execution/vm/runtime"
	"github.com/erigontech/erigon/rpc"
	"github.com/erigontech/erigon/rpc/jsonstream"
)

// The tracer counts what it keeps as keptTraceBytes counts the result, except for the undefined operation, which is
// counted before it faults and then dropped. With the bytes left for exactly that count, it keeps the same result; one
// byte less and the request is over the limit.
func TestOeTracerCountsKeptBytes(t *testing.T) {
	result, budget := traceAllSites(t, 0, true)
	total := budget.Load()
	require.Equal(t, keptTraceBytes(result)+vmTraceOpSize, total)

	var reverted, created, returned, initCode, mem, store bool
	for _, trace := range result.Trace {
		switch r := trace.Result.(type) {
		case *TraceResult:
			reverted = reverted || trace.Error != "" && len(r.Output) > 0
			returned = returned || trace.Error == "" && len(trace.TraceAddress) > 0 && len(r.Output) > 0
		case *CreateTraceResult:
			created = created || len(r.Code) > 0
		}
	}
	for _, op := range result.VmTrace.Ops {
		initCode = initCode || op.Op == vm.CREATE2.String() && op.Sub != nil && len(op.Sub.Code) > 0
		mem = mem || op.Ex != nil && op.Ex.Mem != nil && op.Sub != nil // the output window of a call
		store = store || op.Ex != nil && op.Ex.Store != nil
	}
	require.True(t, reverted && created && returned && initCode && mem && store, "every kind of kept data is counted")

	want, err := json.Marshal(result)
	require.NoError(t, err)
	result, budget = traceAllSites(t, maxTraceBytes-total, true)
	require.False(t, budget.exceeded())
	got, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))

	_, budget = traceAllSites(t, maxTraceBytes-total+1, true)
	require.True(t, budget.exceeded())
}

// Whichever item first does not fit, the tracer keeps nothing it has not counted, and nothing after it. Without vmTrace
// the count is exact, so a single byte kept past the limit fails.
func TestOeTracerKeepsNothingPastLimit(t *testing.T) {
	for _, vmTrace := range []bool{false, true} {
		_, budget := traceAllSites(t, 0, vmTrace)
		total := budget.Load()
		for left := range total {
			result, budget := traceAllSites(t, maxTraceBytes-left, vmTrace)
			require.True(t, budget.exceeded(), left)
			require.LessOrEqual(t, keptTraceBytes(result), left)
		}
	}
}

// However deep the calls nest, the count is at least the size of the trace_call answer: a frame keeps its whole trace
// address.
func TestOeTracerCountsDeepFrames(t *testing.T) {
	result := &TraceCallResult{Trace: []*ParityTrace{}}
	ot := &OeTracer{r: result, budget: new(traceBudget), traceAddr: []int{}}
	_, _, err := runtime.Execute(deepCalls(50), traceLimitWord(64), &runtime.Config{
		GasLimit:  10_000_000,
		EVMConfig: vm.Config{Tracer: ot.Tracer().Hooks},
	})
	require.NoError(t, err)
	require.Len(t, result.Trace, 1+64+50)
	require.Len(t, result.Trace[len(result.Trace)-1].TraceAddress, 65)
	require.Equal(t, keptTraceBytes(result), ot.budget.Load())
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	require.LessOrEqual(t, int64(len(encoded)), ot.budget.Load())
}

// Once a frame of a frame transaction goes over the limit, the next frames add no operation to the vmTrace root.
func TestOeTracerFrameTransactionPastLimit(t *testing.T) {
	result := &TraceCallResult{VmTrace: &VmTrace{Ops: []*VmTraceOp{}}}
	ot := &OeTracer{r: result, budget: new(traceBudget)}
	hooks := ot.Tracer().Hooks
	hooks.OnTxStart(&tracing.VMContext{Rules: &chain.Rules{}}, &types.FrameTransaction{}, accounts.ZeroAddress)
	hooks.EmitEnter(0, byte(vm.CALL), accounts.ZeroAddress, accounts.ZeroAddress, false, nil, mdgas.MdGas{}, uint256.Int{}, nil)
	ot.budget.Store(maxTraceBytes + 1)
	hooks.EmitEnter(1, byte(vm.CALL), accounts.ZeroAddress, accounts.ZeroAddress, false, nil, mdgas.MdGas{}, uint256.Int{}, []byte{0})
	hooks.EmitExit(1, nil, mdgas.MdGasUsage{}, nil, false)
	hooks.EmitExit(0, nil, mdgas.MdGasUsage{}, nil, false)
	require.Len(t, result.Trace, 1)
	require.Empty(t, result.VmTrace.Ops)
}

// Past the limit, the operations that the transaction still runs cost the tracer no allocation.
func TestOeTracerOpcodesPastLimitAllocateNothing(t *testing.T) {
	if race.Enabled {
		t.Skip("the race detector allocates")
	}
	ot := &OeTracer{r: &TraceCallResult{VmTrace: &VmTrace{}}, budget: new(traceBudget)}
	ot.lastVmOp, ot.lastOp = &VmTraceOp{Ex: &VmTraceEx{}}, vm.PUSH1
	ot.budget.Store(maxTraceBytes + 1)
	scope := &vmTraceOpContext{stack: []uint256.Int{*uint256.NewInt(1)}, code: []byte{byte(vm.STOP)}}
	require.Zero(t, testing.AllocsPerRun(100, func() {
		ot.OnOpcodeV2(0, byte(vm.STOP), mdgas.MdGas{}, mdgas.MdGasCost{}, scope, nil, 1, nil)
	}))
}

// ots_traceTransaction counts every entry it keeps, with its input and output, and not the precompile calls it drops.
// Past the limit it keeps nothing, not even a precompile call until its exit.
func TestTransactionTracerCountsKeptBytes(t *testing.T) {
	tracer := NewTransactionTracer(context.Background())
	hooks := tracer.TracingHooks()
	hooks.OnEnterV2(0, byte(vm.CALL), accounts.ZeroAddress, accounts.ZeroAddress, false, make([]byte, 3), mdgas.MdGas{}, uint256.Int{}, nil)
	hooks.OnEnterV2(1, byte(vm.STATICCALL), accounts.ZeroAddress, accounts.ZeroAddress, true, make([]byte, 5), mdgas.MdGas{}, uint256.Int{}, nil)
	hooks.OnExitV2(1, make([]byte, 7), mdgas.MdGasUsage{}, nil, false)
	hooks.OnExitV2(0, make([]byte, 2), mdgas.MdGasUsage{}, nil, false)
	require.Len(t, tracer.Results, 1)
	require.Equal(t, int64(traceFrameSize+2*3+2*2), tracer.budget.Load())

	tracer = NewTransactionTracer(context.Background())
	tracer.budget.Store(maxTraceBytes + 1)
	tracer.TracingHooks().OnEnterV2(1, byte(vm.STATICCALL), accounts.ZeroAddress, accounts.ZeroAddress, true, make([]byte, 5), mdgas.MdGas{}, uint256.Int{}, nil)
	require.Empty(t, tracer.stack)

	for _, tc := range []struct {
		name   string
		left   int64
		kept   int
		output bool
	}{
		{name: "fits", left: traceFrameSize + 2*3 + 2*2, kept: 1, output: true},
		{name: "output does not fit", left: traceFrameSize + 2*3 + 2*2 - 1, kept: 1},
		{name: "input does not fit", left: traceFrameSize + 2*3 - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracer := NewTransactionTracer(context.Background())
			tracer.budget.Store(maxTraceBytes - tc.left)
			hooks := tracer.TracingHooks()
			hooks.OnEnterV2(0, byte(vm.CALL), accounts.ZeroAddress, accounts.ZeroAddress, false, make([]byte, 3), mdgas.MdGas{}, uint256.Int{}, nil)
			hooks.OnExitV2(0, make([]byte, 2), mdgas.MdGasUsage{}, nil, false)
			require.Len(t, tracer.Results, tc.kept)
			require.Equal(t, !tc.output, tracer.budget.exceeded())
			if tc.kept == 1 {
				require.Equal(t, tc.output, tracer.Results[0].Output != nil)
			}
		})
	}
}

// Each trace_* method that keeps the traces of several calls or transactions counts them together, and refuses a
// request whose traces pass the limit, as ots_traceTransaction does. One transaction alone is under the limit.
func TestTraceMethodsLimitTraceSize(t *testing.T) {
	if testing.Short() {
		t.Skip("slow test")
	}
	c := newTraceLimitChain(t)
	api := c.traceAPI()
	ctx := context.Background()

	_, err := api.Call(ctx, c.call(c.inputs, traceLimitOver), []string{TraceTypeTrace}, nil, nil, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_call")
	res, err := api.Call(ctx, c.call(c.inputs, traceLimitHalf), []string{TraceTypeTrace}, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, res.Trace, traceLimitHalf+1)
	_, err = api.Call(ctx, c.call(c.windows, traceLimitOver), []string{TraceTypeVmTrace}, nil, nil, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_call vmTrace")
	_, err = api.Call(ctx, c.call(c.windows, traceLimitOver), []string{TraceTypeTrace}, nil, nil, nil)
	require.NoError(t, err, "the output windows are kept only in the vmTrace")

	half, err := json.Marshal([]any{c.call(c.inputs, traceLimitHalf), []string{TraceTypeTrace}})
	require.NoError(t, err)
	_, err = api.CallMany(ctx, json.RawMessage("["+string(half)+","+string(half)+"]"), nil, nil, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_callMany")
	_, err = api.CallMany(ctx, json.RawMessage("["+string(half)+"]"), nil, nil, nil)
	require.NoError(t, err)

	raw := c.sign(t, c.nonce, traceLimitOver)
	_, err = api.RawTransaction(ctx, raw, []string{TraceTypeTrace})
	require.ErrorIs(t, err, errTraceLimit, "trace_rawTransaction")

	_, err = api.ReplayTransaction(ctx, c.over, []string{TraceTypeTrace}, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_replayTransaction")
	_, err = api.Transaction(ctx, c.over, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_transaction")
	_, err = api.Get(ctx, c.over, []hexutil.Uint64{0}, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_get")
	block := rpc.BlockNumber(c.overBlock)
	err = api.Filter(ctx, TraceFilterRequest{FromBlock: &block, ToBlock: &block}, nil, jsonstream.New(nil))
	require.ErrorIs(t, err, errTraceLimit, "trace_filter")
	_, err = NewOtterscanAPI(newBaseApiForTest(c.m), c.m.DB, 25).TraceTransaction(ctx, c.over)
	require.ErrorIs(t, err, errTraceLimit, "ots_traceTransaction")

	for _, hash := range c.halves {
		traces, err := api.Transaction(ctx, hash, nil)
		require.NoError(t, err)
		require.Len(t, traces, traceLimitHalf+1)
	}
	block = rpc.BlockNumber(c.halvesBlock)
	_, err = api.Block(ctx, block, nil)
	require.ErrorIs(t, err, errTraceLimit, "trace_block")
	for _, traceTypes := range [][]string{{TraceTypeTrace}, {TraceTypeTrace, TraceTypeVmTrace}} {
		_, err = api.ReplayBlockTransactions(ctx, rpc.BlockNumberOrHash{BlockNumber: &block}, traceTypes, nil)
		require.ErrorIs(t, err, errTraceLimit, "trace_replayBlockTransactions %v", traceTypes)
	}
}

const (
	// traceLimitOver calls of traceLimitData bytes each are over the limit.
	traceLimitOver = 300
	// traceLimitHalf calls are over half the limit and under the whole of it.
	traceLimitHalf = 160
	traceLimitData = 256 << 10
)

// traceAllSites traces, with the vmTrace, a transaction that keeps each kind of data the trace counts, on a budget that
// has already counted used bytes.
func traceAllSites(t *testing.T, used int64, vmTrace bool) (*TraceCallResult, *traceBudget) {
	t.Helper()
	// Init code of a contract whose code returns 4 bytes.
	returner := program.New().ReturnViaCodeCopy(program.New().ReturnData([]byte{1, 2, 3, 4}).Bytes()).Bytes()
	reverter := program.New().Mstore([]byte{5, 6, 7}, 0).Push(3).Push(0).Op(vm.REVERT).Bytes()
	code := program.New().Create2(returner, 0)
	// Call the contract with 5 bytes of input and a 32-byte output window.
	code.Push(32).Push(0).Push(5).Push(0).Push(0).Op(vm.DUP6, vm.GAS, vm.CALL, vm.POP, vm.POP)
	code.Create2(reverter, 1).Op(vm.POP)
	code.Sstore(1, 2)
	code.Create2([]byte{0x0c}, 2).Op(vm.POP) // an undefined operation
	code.Return(0, 8)

	result := &TraceCallResult{Trace: []*ParityTrace{}}
	if vmTrace {
		result.VmTrace = &VmTrace{Ops: []*VmTraceOp{}}
	}
	ot := &OeTracer{r: result, budget: new(traceBudget), traceAddr: []int{}}
	ot.budget.Store(used)
	_, _, err := runtime.Execute(code.Bytes(), []byte{9, 9}, &runtime.Config{
		GasLimit:  1_000_000,
		EVMConfig: vm.Config{Tracer: ot.Tracer().Hooks},
	})
	require.NoError(t, err)
	return result, ot.budget
}

// keptTraceBytes counts a trace result as traceBudget counts it.
func keptTraceBytes(r *TraceCallResult) int64 {
	n := 2 * len(r.Output)
	for _, trace := range r.Trace {
		n += traceFrameSize + 2*len(trace.TraceAddress)
		switch action := trace.Action.(type) {
		case *CallTraceAction:
			n += 2 * len(action.Input)
		case *CreateTraceAction:
			n += 2 * len(action.Init)
		}
		switch result := trace.Result.(type) {
		case *TraceResult:
			n += 2 * len(result.Output)
		case *CreateTraceResult:
			n += 2 * len(result.Code)
		}
	}
	var countVmTrace func(*VmTrace)
	countVmTrace = func(vmTrace *VmTrace) {
		n += 2 * len(vmTrace.Code)
		for _, op := range vmTrace.Ops {
			n += vmTraceOpSize
			if op.Ex != nil {
				for _, value := range op.Ex.Push {
					n += len(value) + 3
				}
				if op.Ex.Mem != nil {
					n += len(op.Ex.Mem.Data) - len("0x")
				}
				if op.Ex.Store != nil {
					n += len(op.Ex.Store.Key) + len(op.Ex.Store.Val)
				}
			}
			if op.Sub != nil {
				countVmTrace(op.Sub)
			}
		}
	}
	if r.VmTrace != nil {
		countVmTrace(r.VmTrace)
	}
	return int64(n)
}

// traceLimitChain has two contracts that make as many calls as the first word of their input says: inputs passes
// traceLimitData bytes of memory to each call, windows gives each call an output window of traceLimitData bytes. It
// mines a transaction of traceLimitOver calls to inputs, then a block of two transactions of traceLimitHalf calls, then
// an empty block, so that the block of two is traced in parallel.
type traceLimitChain struct {
	*baseFeeTestChain
	inputs, windows common.Address
	over            common.Hash
	halves          []common.Hash
	overBlock       uint64
	halvesBlock     uint64
	nonce           uint64
}

func newTraceLimitChain(t *testing.T) *traceLimitChain {
	t.Helper()
	bankKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	bank := crypto.PubkeyToAddress(bankKey.PublicKey)
	c := &traceLimitChain{
		inputs:  common.HexToAddress("0x00000000000000000000000000000000cafe1001"),
		windows: common.HexToAddress("0x00000000000000000000000000000000cafe1002"),
	}
	cfg := chain.TestChainOsakaConfig.Copy()
	m := execmoduletester.New(t, execmoduletester.WithGenesisSpec(&types.Genesis{Config: cfg, Alloc: types.GenesisAlloc{
		bank:      {Balance: new(big.Int).Exp(big.NewInt(10), big.NewInt(20), nil)},
		c.inputs:  {Code: callLoop(traceLimitData, 0)},
		c.windows: {Code: callLoop(0, traceLimitData)},
	}}), execmoduletester.WithKey(bankKey))
	c.baseFeeTestChain = &baseFeeTestChain{m: m, bankKey: bankKey, bankAddress: bank, signer: types.LatestSignerForChainID(cfg.ChainID), head: m.Genesis}

	mine := func(calls ...int) (uint64, []common.Hash) {
		var hashes []common.Hash
		pack := c.mineBlock(t, func(block *blockgen.BlockGen) {
			for _, n := range calls {
				txn, err := types.SignTx(c.tx(block.TxNonce(bank), n), *c.signer, bankKey)
				require.NoError(t, err)
				block.AddTx(txn)
				hashes = append(hashes, txn.Hash())
			}
		})
		c.nonce += uint64(len(calls))
		return pack.TopBlock.NumberU64(), hashes
	}
	var over []common.Hash
	c.overBlock, over = mine(traceLimitOver)
	c.over = over[0]
	c.halvesBlock, c.halves = mine(traceLimitHalf, traceLimitHalf)
	mine()
	return c
}

func (c *traceLimitChain) tx(nonce uint64, calls int) types.Transaction {
	return types.NewTransaction(nonce, c.inputs, new(uint256.Int), 1_000_000, uint256.NewInt(1_000_000_000), traceLimitWord(calls))
}

func (c *traceLimitChain) sign(t *testing.T, nonce uint64, calls int) hexutil.Bytes {
	t.Helper()
	txn, err := types.SignTx(c.tx(nonce, calls), *c.signer, c.bankKey)
	require.NoError(t, err)
	var raw bytes.Buffer
	require.NoError(t, txn.MarshalBinary(&raw))
	return raw.Bytes()
}

func (c *traceLimitChain) call(to common.Address, calls int) TraceCallParam {
	gas := hexutil.Uint64(1_000_000)
	data := hexutil.Bytes(traceLimitWord(calls))
	return TraceCallParam{From: &c.bankAddress, To: &to, Gas: &gas, Data: &data}
}

func traceLimitWord(n int) []byte {
	return uint256.NewInt(uint64(n)).PaddedBytes(32)
}

// callLoop returns code that makes as many calls as the first word of its input says, at least one, to an account
// without code, each with inSize bytes of memory as input and an output window of outSize bytes.
func callLoop(inSize, outSize int) []byte {
	p := program.New().Push(0).Op(vm.CALLDATALOAD)
	p, loop := p.Jumpdest()
	p.Call(nil, 0xdead, 0, 0, inSize, 0, outSize).Op(vm.POP)
	p.Push(1).Op(vm.SWAP1, vm.SUB, vm.DUP1).Push(loop).Op(vm.JUMPI)
	return p.Op(vm.STOP).Bytes()
}

// deepCalls returns code that calls itself as many levels deep as the first word of its input says, and at the bottom
// makes the given number of calls to an account without code.
func deepCalls(calls int) []byte {
	recurse := func(bottom uint64) *program.Program {
		p := program.New().Push(0).Op(vm.CALLDATALOAD, vm.DUP1, vm.ISZERO, vm.PUSH2).Append([]byte{byte(bottom >> 8), byte(bottom)})
		p.Op(vm.JUMPI).Push(1).Op(vm.SWAP1, vm.SUB).Push(0).Op(vm.MSTORE)
		return p.Push(0).Push(0).Push(32).Push(0).Push(0).Op(vm.ADDRESS, vm.GAS, vm.CALL, vm.STOP)
	}
	p, _ := recurse(uint64(recurse(0).Size())).Jumpdest()
	p, loop := p.Op(vm.POP).Push(calls).Jumpdest()
	p.Call(nil, 0xdead, 0, 0, 0, 0, 0).Op(vm.POP)
	p.Push(1).Op(vm.SWAP1, vm.SUB, vm.DUP1).Push(loop).Op(vm.JUMPI)
	return p.Op(vm.STOP).Bytes()
}
