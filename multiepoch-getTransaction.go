package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/rpcpool/yellowstone-faithful/compactindexsized"
	"github.com/rpcpool/yellowstone-faithful/deprecated/compactindex36"
	"github.com/rpcpool/yellowstone-faithful/errctx"
	"github.com/rpcpool/yellowstone-faithful/nodetools"
	solanatxmetaparsers "github.com/rpcpool/yellowstone-faithful/solana-tx-meta-parsers"
	"github.com/rpcpool/yellowstone-faithful/telemetry"
	"github.com/sourcegraph/jsonrpc2"
	"go.opentelemetry.io/otel/attribute"
	"k8s.io/klog/v2"
)

type SigExistsIndex interface {
	Has(sig [64]byte) (bool, error)
}

func (multi *MultiEpoch) getAllBucketteers() map[uint64]SigExistsIndex {
	multi.mu.RLock()
	defer multi.mu.RUnlock()
	bucketteers := make(map[uint64]SigExistsIndex, len(multi.epochs))
	for _, epoch := range multi.epochs {
		if epoch.sigExists != nil {
			bucketteers[epoch.Epoch()] = epoch.sigExists
		}
	}
	return bucketteers
}

// isSigIndexNotFound reports whether a sig-to-cid lookup found no entry, in the current or the deprecated index format.
func isSigIndexNotFound(err error) bool {
	return errors.Is(err, compactindexsized.ErrNotFound) || errors.Is(err, compactindex36.ErrNotFound)
}

func sortDescending(vals []uint64) {
	sort.Slice(vals, func(i, j int) bool {
		return vals[i] > vals[j]
	})
}

func sortAscending(vals []uint64) {
	sort.Slice(vals, func(i, j int) bool {
		return vals[i] < vals[j]
	})
}

func (multi *MultiEpoch) findEpochNumberFromSignature(ctx context.Context, sig solana.Signature) (uint64, error) {
	// FLOW:
	// - if one epoch, just return that epoch
	// - if multiple epochs, use sigToEpoch to find the epoch number
	// - if sigToEpoch is not available, linear search through all epochs
	ttok := time.Now()
	defer func() {
		klog.V(4).Infof("findEpochNumberFromSignature took %s", time.Since(ttok))
	}()

	numbers := multi.GetEpochNumbers()
	if len(numbers) == 1 {
		return numbers[0], nil
	}

	// sort from highest to lowest:
	sortDescending(numbers)

	buckets := multi.getAllBucketteers()

	// Search all epochs in parallel:
	jobGroup := NewJobGroup[uint64]()
	for i := range numbers {
		epochNumber := numbers[i]
		jobGroup.Add(func(ctx context.Context) (uint64, error) {
			if ctx.Err() != nil {
				klog.Errorf("Context error while searching for signature %s in epoch %d: %v", sig, epochNumber, ctx.Err())
				return 0, ErrNotFound // context error, return ErrNotFound to indicate not found
			}
			bucket, ok := buckets[epochNumber]
			if !ok {
				return 0, ErrNotFound
			}
			hasStartedAt := time.Now()
			has, err := bucket.Has(sig)
			if err != nil {
				klog.Errorf("Error checking signature %s in epoch %d: %v", sig, epochNumber, err)
				// FirstSuccess keeps searching the other epochs; the error is returned only if none has the signature.
				return 0, fmt.Errorf("failed to check signature in epoch %d: %w", epochNumber, err)
			}
			klog.V(4).Infof("Checked existence of signature %s in epoch %d in %s", sig, epochNumber, time.Since(hasStartedAt))
			if !has {
				return 0, ErrNotFound
			}
			startedGetEpochAt := time.Now()
			epoch, err := multi.GetEpoch(epochNumber)
			if err != nil {
				klog.Errorf("Error getting epoch handler for epoch %d: %v", epochNumber, err)
				return 0, ErrNotFound // treat error as not found, since we don't want one bad epoch to cause the whole search to fail
			}
			klog.V(4).Infof("Retrieved epoch %d in %s", epochNumber, time.Since(startedGetEpochAt))
			findCidFromSigStartedAt := time.Now()
			_, err = epoch.FindCidFromSignature(ctx, sig)
			if err == nil {
				klog.V(4).Infof("Found CID for signature %s in epoch %d in %s", sig, epochNumber, time.Since(findCidFromSigStartedAt))
				return epochNumber, nil
			}
			if !isSigIndexNotFound(err) {
				klog.Errorf("Error looking up signature %s in epoch %d: %v", sig, epochNumber, err)
				return 0, fmt.Errorf("failed to look up signature in epoch %d: %w", epochNumber, err)
			}
			klog.V(4).Infof("Signature %s not found in epoch %d in %s", sig, epochNumber, time.Since(findCidFromSigStartedAt))
			return 0, ErrNotFound
		})
	}
	val, err := jobGroup.RunWithConcurrency(ctx, multi.options.EpochSearchConcurrency)
	// val, err := jobGroup.RunWithConcurrency(ctx, multi.options.EpochSearchConcurrency)
	if err != nil {
		errs, ok := err.(ErrorSlice)
		if !ok {
			// An error occurred while searching one of the epochs.
			return 0, err
		}
		// All epochs were searched, but the signature was not found.
		if errs.All(func(err error) bool {
			return errors.Is(err, ErrNotFound)
		}) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	// The signature was found in one of the epochs.
	return val, nil
}

func (multi *MultiEpoch) handleGetTransaction(ctx context.Context, conn *requestContext, req *jsonrpc2.Request) (*jsonrpc2.Error, error) {
	if multi.CountEpochs() == 0 {
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "no epochs available",
		}, errctx.Wrap(fmt.Errorf("no epochs available"), "GetTransaction_NoEpochsAvailable")
	}

	params, err := parseGetTransactionRequest(req.Params)
	if err != nil {
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInvalidParams,
			Message: "Invalid params",
		}, errctx.Wrap(fmt.Errorf("failed to parse params: %w", err), "GetTransaction_ParseParams")
	}
	if err := params.Validate(); err != nil {
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInvalidParams,
			Message: err.Error(),
		}, errctx.Wrap(fmt.Errorf("failed to validate params: %w", err), "GetTransaction_ValidateParams")
	}

	sig := params.Signature

	// Start span for finding epoch from signature
	epochLookupCtx, epochLookupSpan := telemetry.StartSpan(ctx, "GetTransaction_FindEpochFromSignature")
	epochLookupSpan.SetAttributes(attribute.String("signature", sig.String()))
	startedEpochLookupAt := time.Now()
	epochNumber, err := multi.findEpochNumberFromSignature(epochLookupCtx, sig)
	epochLookupSpan.End()
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			// solana just returns null here in case of transaction not found: {"jsonrpc":"2.0","result":null,"id":1}
			return &jsonrpc2.Error{
				Code:    CodeNotFound,
				Message: "Transaction not found",
			}, errctx.Wrap(fmt.Errorf("failed to find epoch number from signature %s: %w", sig, err), "GetTransaction_FindEpochFromSignature_NotFound")
		}
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "Internal error",
		}, errctx.Wrap(fmt.Errorf("failed to get epoch for signature %s: %w", sig, err), "GetTransaction_FindEpochFromSignature")
	}
	klog.V(4).Infof("Found signature %s in epoch %d in %s", sig, epochNumber, time.Since(startedEpochLookupAt))

	epochHandler, err := multi.GetEpoch(uint64(epochNumber))
	if err != nil {
		return &jsonrpc2.Error{
			Code:    CodeNotAvailable,
			Message: fmt.Sprintf("Epoch %d is not available from this RPC", epochNumber),
		}, errctx.Wrap(fmt.Errorf("failed to get handler for epoch %d: %w", epochNumber, err), "GetTransaction_GetEpochHandler")
	}

	// Start span for getting transaction from epoch
	txRetrievalCtx, txRetrievalSpan := telemetry.StartSpan(ctx, "GetTransaction_GetTransactionFromEpoch")
	txRetrievalSpan.SetAttributes(
		attribute.Int64("epoch", int64(epochNumber)),
		attribute.String("signature", sig.String()),
	)
	transactionNode, transactionCid, err := epochHandler.GetTransaction(WithSubrapghPrefetch(txRetrievalCtx, true), sig)
	txRetrievalSpan.End()
	if err != nil {
		if isSigIndexNotFound(err) {
			// NOTE: solana just returns null here in case of transaction not found: {"jsonrpc":"2.0","result":null,"id":1}
			return &jsonrpc2.Error{
				Code:    CodeNotFound,
				Message: "Transaction not found",
			}, errctx.Wrap(fmt.Errorf("transaction %s not found", sig), "GetTransaction_GetTransactionFromEpoch_NotFound")
		}
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "Internal error",
		}, errctx.Wrap(fmt.Errorf("failed to get Transaction: %w", err), "GetTransaction_GetTransactionFromEpoch")
	}
	{
		conn.ctx.Response.Header.Set("DAG-Root-CID", transactionCid.String())
	}

	// Start span for parsing transaction and metadata
	_, parseSpan := telemetry.StartSpan(ctx, "GetTransaction_ParseTransactionMeta")
	tx, meta, err := nodetools.ParseTransactionAndMetaFromNode(transactionNode, epochHandler.GetDataFrameByCid)
	parseSpan.End()
	if err != nil {
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "Internal error",
		}, errctx.Wrap(fmt.Errorf("failed to decode transaction: %w", err), "GetTransaction_ParseTransactionMeta")
	}
	out := solanatxmetaparsers.NewEncodedTransactionWithStatusMeta(
		tx,
		meta,
	)

	response, err := out.ToUi(*params.Options.Encoding, rpc.TransactionDetailsFull)
	if err != nil {
		return &jsonrpc2.Error{
			Code:    jsonrpc2.CodeInternalError,
			Message: "Internal error",
		}, errctx.Wrap(fmt.Errorf("failed to encode transaction: %w", err), "GetTransaction_EncodeTransaction")
	}

	response.Uint("slot", uint64(transactionNode.Slot))
	{
		// Start span for getting block time
		_, blocktimeSpan := telemetry.StartSpan(ctx, "GetTransaction_GetBlockTime")
		blocktimeSpan.SetAttributes(attribute.Int64("slot", int64(transactionNode.Slot)))
		blocktimeIndex := epochHandler.GetBlocktimeIndex()
		if blocktimeIndex != nil {
			blocktime, err := blocktimeIndex.Get(uint64(transactionNode.Slot))
			blocktimeSpan.End()
			if err != nil {
				return &jsonrpc2.Error{
					Code:    jsonrpc2.CodeInternalError,
					Message: "Internal error",
				}, errctx.Wrap(fmt.Errorf("failed to get block: %v", err), "GetTransaction_GetBlockTime")
			}
			if blocktime == 0 {
				response.Null("blockTime")
			} else {
				response.Int("blockTime", blocktime)
			}
		} else {
			blocktimeSpan.End()
			return &jsonrpc2.Error{
				Code:    jsonrpc2.CodeInternalError,
				Message: "Internal error",
			}, errctx.Wrap(fmt.Errorf("failed to get blocktime: blocktime index is not available"), "GetTransaction_GetBlockTime")
		}
	}

	{
		pos, ok := transactionNode.GetPositionIndex()
		if ok {
			// transactionIndex is Agave's field; position is kept for existing clients.
			response.Int("transactionIndex", int64(pos))
			response.Int("position", int64(pos))
		}
	}
	// reply with the data
	err = conn.Reply(
		ctx,
		req.ID,
		response,
	)
	if err != nil {
		return nil, errctx.Wrap(fmt.Errorf("failed to reply: %w", err), "GetTransaction_Reply")
	}
	return nil, nil
}
