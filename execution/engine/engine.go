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

package engine

import (
	"context"
	"fmt"
	"time"

	ctypes "github.com/berachain/beacon-kit/consensus-types/types"
	engineprimitives "github.com/berachain/beacon-kit/engine-primitives/engine-primitives"
	engineerrors "github.com/berachain/beacon-kit/engine-primitives/errors"
	"github.com/berachain/beacon-kit/errors"
	"github.com/berachain/beacon-kit/execution/client"
	"github.com/berachain/beacon-kit/log"
	"github.com/berachain/beacon-kit/primitives/common"
	"github.com/cenkalti/backoff/v5"
	cmtcfg "github.com/cometbft/cometbft/config"
	lru "github.com/hashicorp/golang-lru/v2"
)

// consensusPhaseBudgetFraction sizes the retry budget of the bounded phases
// as a share of the matching CometBFT timeout.
const consensusPhaseBudgetFraction = 0.75

const (
	// sentPayloadsSize is how many delivered payloads the engine keeps to
	// hand back to an EL that lost them. More than a few, since a height can
	// verify several proposals.
	sentPayloadsSize = 8
	// maxResendDepth is how many blocks back from the requested one the
	// engine sends again. It bounds the extra calls when the EL is syncing
	// for another reason.
	maxResendDepth = 3
)

// Engine is Beacon-Kit's implementation of the `ExecutionEngine`
// from the Ethereum 2.0 Specification.
type Engine struct {
	// ec is the engine client that the engine will use to
	// interact with the execution layer.
	ec *client.EngineClient
	// logger is the logger for the engine.
	logger log.Logger
	// metrics is the metrics for the engine.
	metrics *engineMetrics
	// buildBudget and validateBudget are the retry budgets of PhaseBuild and
	// PhaseValidate. No new attempt starts once the budget is spent. An
	// attempt in flight is not interrupted, so a call takes at most the
	// budget plus one RPC timeout. PhaseFinalize and PhaseStartup are
	// unbounded and ignore these.
	//
	// The CometBFT timeouts only size the budgets. No consensus timer
	// interrupts an ABCI handler.
	buildBudget    time.Duration
	validateBudget time.Duration
	// sentPayloads holds the latest payloads the EL accepted, by block hash.
	sentPayloads *lru.Cache[common.ExecutionHash, ctypes.NewPayloadRequest]
}

// New creates a new Engine. The PhaseBuild and PhaseValidate retry budgets are
// a fraction of TimeoutPropose and TimeoutPrevote. Those timeouts are roughly
// how long the other validators wait for this node's proposal and prevote
// before they move on, so a budget below them keeps the node from holding a
// round the network has already given up on. The mapping is a heuristic, not
// a guarantee. No consensus timer interrupts an ABCI handler, the timeouts
// only size the budgets.
//
// Panics if either timeout is non-positive: zero would yield a zero budget,
// which collapses to unbounded retry and silently undoes the bounded-phase
// contract this constructor enforces.
func New(
	engineClient *client.EngineClient,
	logger log.Logger,
	telemtrySink TelemetrySink,
	consensusCfg *cmtcfg.ConsensusConfig,
) *Engine {
	if consensusCfg.TimeoutPropose <= 0 || consensusCfg.TimeoutPrevote <= 0 {
		panic(fmt.Sprintf(
			"engine.New: ConsensusConfig timeouts must be positive (TimeoutPropose=%v, TimeoutPrevote=%v)",
			consensusCfg.TimeoutPropose, consensusCfg.TimeoutPrevote,
		))
	}
	sentPayloads, err := lru.New[common.ExecutionHash, ctypes.NewPayloadRequest](sentPayloadsSize)
	if err != nil {
		panic(err)
	}
	ee := &Engine{
		ec:             engineClient,
		logger:         logger,
		metrics:        newEngineMetrics(telemtrySink, logger),
		buildBudget:    time.Duration(float64(consensusCfg.TimeoutPropose) * consensusPhaseBudgetFraction),
		validateBudget: time.Duration(float64(consensusCfg.TimeoutPrevote) * consensusPhaseBudgetFraction),
		sentPayloads:   sentPayloads,
	}
	ee.logRetryBudgets(consensusCfg.TimeoutPropose, consensusCfg.TimeoutPrevote)
	return ee
}

// logRetryBudgets logs the retry budgets of the bounded phases, the longest
// call each allows and whether they leave room to retry a call that hit the
// RPC timeout. It warns when the RPC timeout alone outlasts a consensus
// timeout, since then a single attempt can hold a round the network has
// moved past.
func (ee *Engine) logRetryBudgets(timeoutPropose, timeoutPrevote time.Duration) {
	var (
		rpcTimeout    = ee.ec.GetRPCTimeout()
		retryInterval = ee.ec.GetRPCRetryInterval()
	)
	fields := []any{
		"build_budget", ee.buildBudget.String(),
		"validate_budget", ee.validateBudget.String(),
		"rpc_timeout", rpcTimeout.String(),
		"build_max_call", (ee.buildBudget + rpcTimeout).String(),
		"validate_max_call", (ee.validateBudget + rpcTimeout).String(),
		"build_retries_timeouts", retriesTimeouts(ee.buildBudget, rpcTimeout, retryInterval),
		"validate_retries_timeouts", retriesTimeouts(ee.validateBudget, rpcTimeout, retryInterval),
	}
	if rpcTimeout > timeoutPropose || rpcTimeout > timeoutPrevote {
		ee.logger.Warn("Engine API RPC timeout exceeds a consensus timeout, one call can outlast the round", fields...)
		return
	}
	ee.logger.Info("Engine API retry budgets", fields...)
}

// retriesTimeouts reports whether a call that hit the RPC timeout still has
// budget left for another attempt.
func retriesTimeouts(budget, rpcTimeout, retryInterval time.Duration) bool {
	return budget >= rpcTimeout+retryInterval
}

// GetPayload returns the payload and blobs bundle for the given slot.
func (ee *Engine) GetPayload(
	ctx context.Context,
	req *ctypes.GetPayloadRequest,
) (ctypes.BuiltExecutionPayloadEnv, error) {
	return ee.ec.GetPayload(
		ctx, req.PayloadID,
		req.ForkVersion,
	)
}

// NotifyForkchoiceUpdate notifies the execution client of a forkchoice update.
//
// Retry policy is selected by phase:
//   - PhaseBuild and PhaseValidate are bounded so a stuck EL can't trap
//     consensus.
//   - PhaseFinalize and PhaseStartup are unbounded *for transient signals*
//     (transport errors, 5xx, SYNCING) so a brief EL outage doesn't drop a
//     block that consensus has already agreed on.
//
// Fatal errors (HTTP 4xx, pre-defined JSON-RPC errors like parse / invalid
// request) are Permanent in *every* phase including Finalize. They encode
// "this request will never succeed against this EL" — retrying forever turns
// a misconfigured JWT or wrong chain ID into a silent node hang. Brief
// outages produce IsNonFatalError signals, which the case above handles.
func (ee *Engine) NotifyForkchoiceUpdate(
	ctx context.Context,
	req *ctypes.ForkchoiceUpdateRequest,
	phase engineprimitives.EnginePhase,
) (*engineprimitives.PayloadID, error) {
	hasPayloadAttributes := req.PayloadAttributes != nil
	// retrying is set when the last attempt failed with a retryable error.
	var retrying bool

	payloadID, err := backoff.Retry(
		ctx,
		func() (*engineprimitives.PayloadID, error) {
			retrying = false
			attemptDeadline := time.Now().Add(ee.ec.GetRPCTimeout())
			ee.metrics.markNotifyForkchoiceUpdateCalled(hasPayloadAttributes)
			payloadID, err := ee.ec.ForkchoiceUpdated(
				ctx, req.State, req.PayloadAttributes, req.ForkVersion,
			)

			switch {
			case err == nil:
				ee.metrics.markForkchoiceUpdateValid(req.State, hasPayloadAttributes, payloadID)
				if payloadID == nil && hasPayloadAttributes {
					ee.logger.Warn(
						"Received nil payload ID on VALID engine response",
						"head_eth1_hash", req.State.HeadBlockHash,
						"safe_eth1_hash", req.State.SafeBlockHash,
						"finalized_eth1_hash", req.State.FinalizedBlockHash,
					)
					return nil, backoff.Permanent(ErrNilPayloadOnValidResponse)
				}
				return payloadID, nil

			case errors.IsAny(err, engineerrors.ErrSyncingPayloadStatus):
				ee.logger.Info("NotifyForkchoiceUpdate: EL syncing. Retrying...", "phase", phase)
				ee.metrics.markForkchoiceUpdateSyncing(req.State, err)
				ee.resendPayload(ctx, attemptDeadline, req.State.HeadBlockHash)
				retrying = true
				return nil, err

			case client.IsNonFatalError(err):
				ee.logger.Info(
					"NotifyForkchoiceUpdate: EL returns non fatal error. Retrying...",
					"phase", phase,
					"err", err,
				)
				ee.metrics.markForkchoiceUpdateNonFatalError(err)
				retrying = true
				return nil, err

			case errors.Is(err, engineerrors.ErrInvalidPayloadStatus):
				ee.logger.Error("NotifyForkchoiceUpdate: EL returned invalid payload.", "phase", phase)
				ee.metrics.markForkchoiceUpdateInvalid(req.State, err)
				return nil, backoff.Permanent(err)

			case client.IsFatalError(err):
				ee.logger.Info(
					"NotifyForkchoiceUpdate: EL returns fatal error.",
					"phase", phase,
					"err", err,
				)
				ee.metrics.markForkchoiceUpdateFatalError(err)
				return nil, backoff.Permanent(err)

			default:
				ee.logger.Info(
					"NotifyForkchoiceUpdate: EL returns unknown error.",
					"phase", phase,
					"err", err,
				)
				ee.metrics.markForkchoiceUpdateUndefinedError(err)
				return nil, backoff.Permanent(err)
			}
		},
		backoff.WithBackOff(ee.newBackoff()),
		backoff.WithMaxTries(0),
		backoff.WithMaxElapsedTime(ee.phaseMaxElapsedTime(phase)),
	)
	if err != nil && retrying {
		err = ee.budgetExhausted(ctx, err, phase)
	}
	return payloadID, err
}

// NotifyNewPayload notifies the execution client of the new payload.
func (ee *Engine) NotifyNewPayload(
	ctx context.Context,
	req ctypes.NewPayloadRequest,
	phase engineprimitives.EnginePhase,
) error {
	var (
		payloadHash       = req.GetExecutionPayload().GetBlockHash()
		payloadParentHash = req.GetExecutionPayload().GetParentHash()
		// retrying is set when the last attempt failed with a retryable error.
		retrying bool
	)

	_, err := backoff.Retry(
		ctx,
		func() (*common.ExecutionHash, error) {
			retrying = false
			attemptDeadline := time.Now().Add(ee.ec.GetRPCTimeout())
			ee.metrics.markNewPayloadCalled(payloadHash, payloadParentHash)
			lastValidHash, err := ee.ec.NewPayload(ctx, req)

			switch {
			case err == nil:
				ee.metrics.markNewPayloadValid(payloadHash, payloadParentHash)
				ee.sentPayloads.Add(payloadHash, req)
				return lastValidHash, nil

			case errors.IsAny(err, engineerrors.ErrSyncingPayloadStatus, engineerrors.ErrAcceptedPayloadStatus):
				ee.metrics.markNewPayloadAcceptedSyncingPayloadStatus(err, payloadHash, payloadParentHash)
				// The EL may have lost the parent, which makes it answer SYNCING.
				ee.resendPayload(ctx, attemptDeadline, payloadParentHash)
				// Finalize/Startup accept SYNCING because the caller sends an
				// FCU to this payload next, which makes the EL sync (see the
				// PhaseFinalize doc). The verifying phases must retry until
				// the EL is caught up so they can verify the block.
				if phase == engineprimitives.PhaseFinalize || phase == engineprimitives.PhaseStartup {
					ee.logger.Warn(
						"NotifyNewPayload: pushed new payload to SYNCING/ACCEPTED node.",
						"phase", phase,
						"err", err,
						"blockNum", req.GetExecutionPayload().GetNumber(),
						"blockHash", payloadHash,
					)
					ee.sentPayloads.Add(payloadHash, req)
					return &common.ExecutionHash{}, nil
				}
				ee.logger.Info(
					"NotifyNewPayload: EL returns non valid status. Retrying...",
					"phase", phase,
					"err", err,
				)
				retrying = true
				return nil, err

			case client.IsNonFatalError(err):
				ee.logger.Info(
					"NotifyNewPayload: EL returns non fatal error. Retrying...",
					"phase", phase,
					"err", err,
				)
				if lastValidHash == nil {
					lastValidHash = &common.ExecutionHash{}
				}
				ee.metrics.markNewPayloadNonFatalError(payloadHash, *lastValidHash, err)
				retrying = true
				return nil, err

			case errors.Is(err, engineerrors.ErrInvalidPayloadStatus):
				ee.logger.Error("NotifyNewPayload: EL returned invalid payload.", "phase", phase)
				ee.metrics.markNewPayloadInvalidPayloadStatus(payloadHash)
				return nil, backoff.Permanent(err)

			case client.IsFatalError(err):
				ee.logger.Error(
					"NotifyNewPayload: EL returns fatal error.",
					"phase", phase,
					"err", err,
				)
				if lastValidHash == nil {
					lastValidHash = &common.ExecutionHash{}
				}
				ee.metrics.markNewPayloadFatalError(payloadHash, *lastValidHash, err)
				return nil, backoff.Permanent(err)

			default:
				ee.logger.Error(
					"NotifyNewPayload: EL returns unknown error.",
					"phase", phase,
					"err", err,
				)
				ee.metrics.markNewPayloadUndefinedError(payloadHash, err)
				return nil, backoff.Permanent(err)
			}
		},
		backoff.WithBackOff(ee.newBackoff()),
		backoff.WithMaxTries(0),
		backoff.WithMaxElapsedTime(ee.phaseMaxElapsedTime(phase)),
	)
	if err != nil && retrying {
		err = ee.budgetExhausted(ctx, err, phase)
	}
	return err
}

// resendPayload sends the payload with the given block hash to the EL again,
// if the engine delivered it before. The EL keeps a payload in memory until
// it persists the block, so a restart can lose it.
//
// It is best effort and the caller keeps retrying its own call. The deadline
// is the one of the caller's attempt, so an attempt still takes at most one
// RPC timeout.
func (ee *Engine) resendPayload(ctx context.Context, deadline time.Time, hash common.ExecutionHash) {
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ee.resendPayloadChain(ctx, hash, maxResendDepth)
}

// resendPayloadChain sends the payload with the given block hash again and
// reports whether the EL has the block now. If the EL is missing the parent
// as well, it sends the parent first, up to depth blocks.
func (ee *Engine) resendPayloadChain(ctx context.Context, hash common.ExecutionHash, depth int) bool {
	req, ok := ee.sentPayloads.Get(hash)
	if !ok || depth == 0 {
		return false
	}
	_, err := ee.ec.NewPayload(ctx, req)
	if errors.IsAny(err, engineerrors.ErrSyncingPayloadStatus, engineerrors.ErrAcceptedPayloadStatus) &&
		ee.resendPayloadChain(ctx, req.GetExecutionPayload().GetParentHash(), depth-1) {
		// The EL has the parent now, so it can take this payload.
		_, err = ee.ec.NewPayload(ctx, req)
	}
	if err != nil {
		return false
	}
	ee.metrics.markPayloadResent(hash)
	return true
}

// budgetExhausted wraps the error of a retry loop that gave up on a retryable
// error. A cancelled context ends the loop too, and is returned as is.
func (ee *Engine) budgetExhausted(
	ctx context.Context,
	err error,
	phase engineprimitives.EnginePhase,
) error {
	if ctx.Err() != nil {
		return err
	}
	return fmt.Errorf(
		"%w, phase %s, budget %s: %w",
		ErrRetryBudgetExhausted, phase, ee.phaseMaxElapsedTime(phase), err,
	)
}

// phaseMaxElapsedTime returns the backoff MaxElapsedTime for a given phase.
// 0 means unbounded.
func (ee *Engine) phaseMaxElapsedTime(phase engineprimitives.EnginePhase) time.Duration {
	switch phase {
	case engineprimitives.PhaseBuild:
		return ee.buildBudget
	case engineprimitives.PhaseValidate:
		return ee.validateBudget
	case engineprimitives.PhaseFinalize, engineprimitives.PhaseStartup:
		return 0
	default:
		// Unknown phase: bound conservatively so a wiring bug can't introduce
		// an infinite retry by accident.
		return ee.validateBudget
	}
}

func (ee *Engine) newBackoff() *backoff.ExponentialBackOff {
	// Configure backoff. Between each retry it waits RPCRetryInterval, growing
	// exponentially up to RPCMaxRetryInterval. MaxElapsedTime is set per-call
	// via phaseMaxElapsedTime.
	engineAPIBackoff := backoff.NewExponentialBackOff()
	engineAPIBackoff.InitialInterval = ee.ec.GetRPCRetryInterval()
	engineAPIBackoff.MaxInterval = ee.ec.GetRPCMaxRetryInterval()
	return engineAPIBackoff
}
