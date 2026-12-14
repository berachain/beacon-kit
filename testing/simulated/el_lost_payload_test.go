//go:build simulated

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
// AN "AS IS" BASIS. LICENSOR HEREBY DISCLAIMS ALL WARRANTIES AND CONDITIONS,
// EXPRESS OR IMPLIED, INCLUDING (WITHOUT LIMITATION) WARRANTIES OF
// MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE, NON-INFRINGEMENT, AND
// TITLE.

package simulated_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/berachain/beacon-kit/chain"
	"github.com/berachain/beacon-kit/config/spec"
	"github.com/cometbft/cometbft/abci/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ory/dockertest"
	"github.com/stretchr/testify/suite"
)

// ELLostPayloadSuite covers an EL that restarts and comes back without a
// block the CL already delivered to it. The chain spec enables stable block
// time from height 2, as on devnet and mainnet. That turns on state caching,
// so a block verified in ProcessProposal is finalized through the cached path.
type ELLostPayloadSuite struct {
	rpcProxyNode
}

func TestELLostPayloadSuite(t *testing.T) {
	suite.Run(t, new(ELLostPayloadSuite))
}

func (s *ELLostPayloadSuite) SetupTest() {
	s.setup(ProvideCachingChainSpec)
}

func ProvideCachingChainSpec() (chain.Spec, error) {
	specData := spec.TestnetChainSpecData()
	specData.GenesisTime = 0
	specData.Deneb1ForkTime = 30
	specData.ElectraForkTime = 9999999999999999
	specData.Electra1ForkTime = 9999999999999999
	specData.FuluForkTime = 9999999999999999
	specData.Config.ConsensusUpdateHeight = 1
	specData.Config.ConsensusEnableHeight = 2
	return chain.NewSpec(specData)
}

// fcuBlocker answers forkchoiceUpdated with 503 while blocked and forwards
// everything else to the suite's proxy.
type fcuBlocker struct {
	next    http.Handler
	blocked atomic.Bool
}

func (b *fcuBlocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	var req rpcRequest
	_ = json.Unmarshal(body, &req)
	if b.blocked.Load() && isForkchoiceUpdatedMethod(req.Method) {
		http.Error(w, "fcu blocked", http.StatusServiceUnavailable)
		return
	}
	b.next.ServeHTTP(w, r)
}

// restartEL kills and restarts the EL container, points the proxy at its new
// auth port and returns a client for its eth RPC.
func (s *ELLostPayloadSuite) restartEL() *ethclient.Client {
	pool, err := dockertest.NewPool("")
	s.Require().NoError(err)
	id := s.ElHandle.Container.ID
	s.Require().NoError(pool.Client.RestartContainer(id, 0))
	var el *ethclient.Client
	s.Require().NoError(pool.Retry(func() error {
		c, inspectErr := pool.Client.InspectContainer(id)
		if inspectErr != nil {
			return inspectErr
		}
		auth, eth := c.NetworkSettings.Ports["8551/tcp"], c.NetworkSettings.Ports["8545/tcp"]
		if len(auth) == 0 || len(eth) == 0 {
			return fmt.Errorf("ports not published yet")
		}
		s.errProxy.targetURL = "http://localhost:" + auth[0].HostPort
		var rpcErr error
		if el, rpcErr = ethclient.Dial("http://localhost:" + eth[0].HostPort); rpcErr != nil {
			return rpcErr
		}
		_, rpcErr = el.BlockNumber(s.CtxComet)
		return rpcErr
	}))
	return el
}

// TestFinalizeBlock_CachedPath_ELRestart covers an EL restart between
// ProcessProposal and FinalizeBlock. The block is verified in ProcessProposal,
// so FinalizeBlock takes the cached path and sends only the post block FCU.
// The restarted EL has lost the block, which it only held in memory, and
// answers SYNCING. FinalizeBlock must then send the payload again, otherwise
// the FCU is retried forever.
func (s *ELLostPayloadSuite) TestFinalizeBlock_CachedPath_ELRestart() {
	const (
		height  = 3
		timeout = 30 * time.Second
	)
	blocker := &fcuBlocker{next: s.errProxy}
	s.errProxyServer.Config.Handler = blocker

	pp := s.prepareProposal(height)

	// Keep the optimistic build FCU away from the EL, so the block is only
	// known to it through newPayload. On a real network this is the normal
	// case: only the next proposer sends that FCU.
	blocker.blocked.Store(true)
	newPayloadBefore := s.errProxy.newPayloadCalls.Load()
	processResp, err := s.SimComet.Comet.ProcessProposal(s.CtxComet, pp.processRequest())
	s.Require().NoError(err)
	s.Require().Equal(types.ResponseProcessProposal_ACCEPT, processResp.Status)
	s.Require().Equal(int32(1), s.errProxy.newPayloadCalls.Load()-newPayloadBefore)
	// Let the optimistic build give up.
	time.Sleep(maxBoundedCall + time.Second)

	el := s.restartEL()
	elHead, err := el.BlockNumber(s.CtxComet)
	s.Require().NoError(err)
	s.Require().Equal(uint64(height-1), elHead, "the EL must have lost the block it only saw through newPayload")

	blocker.blocked.Store(false)
	s.LogBuffer.Reset()
	newPayloadBefore = s.errProxy.newPayloadCalls.Load()

	done := make(chan error, 1)
	go func() {
		_, finalizeErr := s.SimComet.Comet.FinalizeBlock(s.CtxComet, pp.finalizeRequest())
		done <- finalizeErr
	}()
	select {
	case finalizeErr := <-done:
		s.Require().NoError(finalizeErr)
	case <-time.After(timeout):
		// Release the blocked handler so teardown can run.
		s.CtxAppCancelFn()
		s.Require().Fail("FinalizeBlock still blocked", "after %s", timeout)
	}

	s.Require().Contains(s.LogBuffer.String(), "EL syncing, sent delivered payload again")
	s.Require().Equal(int32(1), s.errProxy.newPayloadCalls.Load()-newPayloadBefore)
	elHead, err = el.BlockNumber(s.CtxComet)
	s.Require().NoError(err)
	s.Require().Equal(uint64(height), elHead, "the EL must have the finalized block as head")
}
