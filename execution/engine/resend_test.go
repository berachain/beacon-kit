// SPDX-License-Identifier: BUSL-1.1
//
// Copyright (C) 2025, Berachain Foundation. All rights reserved.
// Use of this software is governed by the Business Source License included
// in the LICENSE file of this repository and at www.mariadb.com/bsl11.
//
// ANY USE OF THE LICENSED WORK IN VIOLATION OF THIS LICENSE WILL AUTOMATICALLY
// TERMINATE YOUR RIGHTS UNDER THIS LICENSE FOR THE CURRENT AND ALL OTHER
// VERSIONS OF THE LICENSED WORK.
//
// THIS LICENSE DOES NOT GRANT YOU ANY RIGHT IN ANY TRADEMARK OR LOGO OF
// LICENSOR OR ITS AFFILIATES (PROVIDED THAT YOU MAY USE A TRADEMARK OR LOGO OF
// LICENSOR AS EXPRESSLY REQUIRED BY THIS LICENSE).
//
// TO THE EXTENT PERMITTED BY APPLICABLE LAW, THE LICENSED WORK IS PROVIDED ON
// AN “AS IS” BASIS. LICENSOR HEREBY DISCLAIMS ALL WARRANTIES AND CONDITIONS,
// EXPRESS OR IMPLIED, INCLUDING (WITHOUT LIMITATION) WARRANTIES OF
// MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE, NON-INFRINGEMENT, AND
// TITLE.

//nolint:testpackage // sets unexported budgets.
package engine

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ctypes "github.com/berachain/beacon-kit/consensus-types/types"
	engineprimitives "github.com/berachain/beacon-kit/engine-primitives/engine-primitives"
	"github.com/berachain/beacon-kit/execution/client"
	"github.com/berachain/beacon-kit/log/noop"
	"github.com/berachain/beacon-kit/primitives/common"
	"github.com/berachain/beacon-kit/primitives/math"
	"github.com/berachain/beacon-kit/primitives/net/jwt"
	"github.com/berachain/beacon-kit/primitives/net/url"
	"github.com/berachain/beacon-kit/primitives/version"
	cmtcfg "github.com/cometbft/cometbft/config"
	"github.com/stretchr/testify/require"
)

// fakeEL answers newPayload with VALID if it knows the parent and SYNCING
// otherwise, and forkchoiceUpdated with VALID if it knows the head.
type fakeEL struct {
	mu          sync.Mutex
	known       map[string]bool
	newPayloads []string
}

func (el *fakeEL) forget(hashes ...common.ExecutionHash) {
	el.mu.Lock()
	defer el.mu.Unlock()
	for _, h := range hashes {
		delete(el.known, h.String())
	}
	el.newPayloads = nil
}

func (el *fakeEL) sent() []string {
	el.mu.Lock()
	defer el.mu.Unlock()
	return append([]string(nil), el.newPayloads...)
}

func (el *fakeEL) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     json.RawMessage   `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Params) == 0 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var arg struct {
		BlockHash     string `json:"blockHash"`
		ParentHash    string `json:"parentHash"`
		HeadBlockHash string `json:"headBlockHash"`
	}
	_ = json.Unmarshal(req.Params[0], &arg)

	el.mu.Lock()
	defer el.mu.Unlock()
	status := "SYNCING"
	switch {
	case strings.HasPrefix(req.Method, "engine_newPayload"):
		el.newPayloads = append(el.newPayloads, arg.BlockHash)
		if el.known[arg.ParentHash] {
			el.known[arg.BlockHash] = true
			status = "VALID"
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"status":%q}}`, req.ID, status)
	case strings.HasPrefix(req.Method, "engine_forkchoiceUpdated"):
		if el.known[arg.HeadBlockHash] {
			status = "VALID"
		}
		_, _ = fmt.Fprintf(w,
			`{"jsonrpc":"2.0","id":%s,"result":{"payloadStatus":{"status":%q},"payloadId":null}}`, req.ID, status)
	default:
		http.Error(w, "unexpected method", http.StatusBadRequest)
	}
}

type noopSink struct{}

func (noopSink) IncrementCounter(string, ...string)        {}
func (noopSink) MeasureSince(string, time.Time, ...string) {}

var genesisHash = common.ExecutionHash{0xff}

// setupResendTest returns an engine wired to a fake EL that knows genesisHash.
func setupResendTest(t *testing.T) (*Engine, *fakeEL) {
	t.Helper()
	el := &fakeEL{known: map[string]bool{genesisHash.String(): true}}
	srv := httptest.NewServer(el)
	t.Cleanup(srv.Close)

	dialURL, err := url.NewFromRaw(srv.URL)
	require.NoError(t, err)
	secret, err := jwt.NewRandom()
	require.NoError(t, err)
	cfg := client.DefaultConfig()
	cfg.RPCDialURL = dialURL
	cfg.RPCRetryInterval = time.Millisecond

	logger := noop.NewLogger[any]()
	ec := client.New(&cfg, logger, secret, noopSink{}, big.NewInt(1))
	ee := New(ec, logger, noopSink{}, cmtcfg.DefaultConsensusConfig())
	return ee, el
}

func payloadRequest(t *testing.T, hash, parent common.ExecutionHash) ctypes.NewPayloadRequest {
	t.Helper()
	forkVersion := version.Deneb1()
	blk, err := ctypes.NewBeaconBlockWithVersion(math.Slot(1), math.ValidatorIndex(0), common.Root{}, forkVersion)
	require.NoError(t, err)
	versionable := ctypes.NewVersionable(forkVersion)
	blk.Body = &ctypes.BeaconBlockBody{
		Versionable: versionable,
		ExecutionPayload: &ctypes.ExecutionPayload{
			Versionable:   versionable,
			BlockHash:     hash,
			ParentHash:    parent,
			BaseFeePerGas: math.NewU256(0),
		},
	}
	req, err := ctypes.BuildNewPayloadRequestFromFork(blk, nil)
	require.NoError(t, err)
	return req
}

func fcuRequest(head common.ExecutionHash) *ctypes.ForkchoiceUpdateRequest {
	return ctypes.BuildForkchoiceUpdateRequestNoAttrs(
		&engineprimitives.ForkchoiceStateV1{HeadBlockHash: head}, version.Deneb1(),
	)
}

// deliverChain sends a chain of payloads on top of genesisHash to the EL.
func deliverChain(t *testing.T, ee *Engine, hashes ...common.ExecutionHash) {
	t.Helper()
	parent := genesisHash
	for _, h := range hashes {
		require.NoError(t, ee.NotifyNewPayload(t.Context(), payloadRequest(t, h, parent), engineprimitives.PhaseValidate))
		parent = h
	}
}

func TestForkchoiceUpdate_ResendsLostHead(t *testing.T) {
	t.Parallel()
	ee, el := setupResendTest(t)
	a, b, c := common.ExecutionHash{0xa}, common.ExecutionHash{0xb}, common.ExecutionHash{0xc}
	deliverChain(t, ee, a, b, c)

	// The EL lost the head: it is sent again.
	el.forget(c)
	_, err := ee.NotifyForkchoiceUpdate(t.Context(), fcuRequest(c), engineprimitives.PhaseBuild)
	require.NoError(t, err)
	require.Equal(t, []string{c.String()}, el.sent())

	// The EL lost the head and its parent: the parent goes first.
	el.forget(b, c)
	_, err = ee.NotifyForkchoiceUpdate(t.Context(), fcuRequest(c), engineprimitives.PhaseBuild)
	require.NoError(t, err)
	require.Equal(t, []string{c.String(), b.String(), c.String()}, el.sent())
}

func TestNewPayload_ResendsLostParent(t *testing.T) {
	t.Parallel()
	ee, el := setupResendTest(t)
	a, b, c := common.ExecutionHash{0xa}, common.ExecutionHash{0xb}, common.ExecutionHash{0xc}
	deliverChain(t, ee, a, b)

	el.forget(b)
	require.NoError(t, ee.NotifyNewPayload(t.Context(), payloadRequest(t, c, b), engineprimitives.PhaseValidate))
	require.Equal(t, []string{c.String(), b.String(), c.String()}, el.sent())

	// In PhaseFinalize the SYNCING answer is accepted without a retry. The
	// parent is still sent again, and the FCU that follows sends the payload.
	d := common.ExecutionHash{0xd}
	el.forget(c)
	require.NoError(t, ee.NotifyNewPayload(t.Context(), payloadRequest(t, d, c), engineprimitives.PhaseFinalize))
	require.Equal(t, []string{d.String(), c.String()}, el.sent())
	_, err := ee.NotifyForkchoiceUpdate(t.Context(), fcuRequest(d), engineprimitives.PhaseFinalize)
	require.NoError(t, err)
}

func TestForkchoiceUpdate_ResendIsBounded(t *testing.T) {
	t.Parallel()
	ee, el := setupResendTest(t)
	a, b, c, d := common.ExecutionHash{0xa}, common.ExecutionHash{0xb}, common.ExecutionHash{0xc}, common.ExecutionHash{0xd}
	deliverChain(t, ee, a, b, c, d)
	// Both calls below run the budget out.
	ee.buildBudget = 200 * time.Millisecond

	// A head the engine never delivered is not sent.
	el.forget()
	_, err := ee.NotifyForkchoiceUpdate(t.Context(), fcuRequest(common.ExecutionHash{0xe}), engineprimitives.PhaseBuild)
	require.ErrorIs(t, err, ErrRetryBudgetExhausted)
	require.Empty(t, el.sent())

	// The EL lost more blocks than maxResendDepth: the engine sends the
	// latest maxResendDepth per attempt and gives up with the budget.
	el.forget(a, b, c, d)
	_, err = ee.NotifyForkchoiceUpdate(t.Context(), fcuRequest(d), engineprimitives.PhaseBuild)
	require.ErrorIs(t, err, ErrRetryBudgetExhausted)
	sent := el.sent()
	require.GreaterOrEqual(t, len(sent), maxResendDepth)
	require.Equal(t, []string{d.String(), c.String(), b.String()}, sent[:maxResendDepth])
	require.NotContains(t, sent, a.String())
}
