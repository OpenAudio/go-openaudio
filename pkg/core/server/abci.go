package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	v1 "github.com/OpenAudio/go-openaudio/pkg/api/core/v1"
	"github.com/OpenAudio/go-openaudio/pkg/api/core/v1beta1"
	"github.com/OpenAudio/go-openaudio/pkg/common"
	"github.com/OpenAudio/go-openaudio/pkg/core/config"
	"github.com/OpenAudio/go-openaudio/pkg/core/db"
	"github.com/OpenAudio/go-openaudio/pkg/env"
	abcitypes "github.com/cometbft/cometbft/abci/types"
	cfg "github.com/cometbft/cometbft/config"
	"github.com/cometbft/cometbft/crypto/ed25519"
	cmtflags "github.com/cometbft/cometbft/libs/cli/flags"
	nm "github.com/cometbft/cometbft/node"
	"github.com/cometbft/cometbft/p2p"
	"github.com/cometbft/cometbft/privval"
	"github.com/cometbft/cometbft/proxy"
	"github.com/cometbft/cometbft/rpc/client/local"
	cometbfttypes "github.com/cometbft/cometbft/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// state that the abci specifically relies on
type ABCIState struct {
	onGoingBlock     pgx.Tx
	finalizedTxs     []string
	lastRetainHeight int64
}

func NewABCIState(initialRetainHeight int64) *ABCIState {
	return &ABCIState{
		onGoingBlock:     nil,
		finalizedTxs:     []string{},
		lastRetainHeight: initialRetainHeight,
	}
}

var _ abcitypes.Application = (*Server)(nil)

// initializes the cometbft node and the abci application which is the server itself
// connects the local rpc instance to the abci application once successfully created
func (s *Server) startABCI(ctx context.Context) error {
	s.StartProcess(ProcessStateABCI)

	select {
	case <-ctx.Done():
		s.logger.Error("abci ctx done")
		return ctx.Err()
	case <-s.awaitEthReady:
	}
	s.logger.Info("starting abci")

	// Before the node starts, so no block or restore is writing these tables.
	s.repairUnloggedTables(ctx)

	cometConfig := s.cometbftConfig
	pv := privval.LoadFilePV(
		cometConfig.PrivValidatorKeyFile(),
		cometConfig.PrivValidatorStateFile(),
	)

	nodeKey, err := p2p.LoadNodeKey(cometConfig.NodeKeyFile())
	if err != nil {
		return fmt.Errorf("failed to load node's key: %v", err)
	}

	nodeLogger, err := cmtflags.ParseLogLevel(s.config.CometLogLevel, setupNodeLogger(), "error")
	if err != nil {
		return fmt.Errorf("failed to parse log level: %v", err)
	}

	// query for existing blocks
	alreadySynced := true
	latestBlock, err := s.db.GetLatestBlock(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		alreadySynced = false
	} else if err != nil {
		return fmt.Errorf("db not ready for ABCI: %v", err)
	} else if isForeignChainBlock(latestBlock, s.config.GenesisFile.ChainID) {
		if err := s.resetForeignChainState(ctx, latestBlock); err != nil {
			s.ErrorProcess(ProcessStateABCI, err.Error())
			return err
		}
		latestBlock = db.CoreBlock{}
		alreadySynced = false
	}
	if err := checkCometDataFiles(cometConfig, latestBlock.Height); err != nil {
		s.ErrorProcess(ProcessStateABCI, err.Error())
		return err
	}

	s.logger.Info("got latest block", zap.Bool("ss_enabled", s.config.StateSync.Enable), zap.Bool("already_synced", alreadySynced), zap.Int("rpc_servers", len(s.config.StateSync.RPCServers)))

	// Restore in-progress state sync tracking from stored metadata (e.g. after a restart
	// mid-download). CometBFT will re-offer the snapshot and ApplySnapshotChunk will reuse
	// any chunks already on disk, so we never need to bypass CometBFT's state sync — doing
	// so would leave CometBFT's state.db at height 0 and cause a handshake mismatch.
	if s.config.StateSync.Enable && !alreadySynced {
		offeredSnapshot, err := s.GetOfferedSnapshot()
		if err == nil && offeredSnapshot != nil {
			s.snapshotMutex.Lock()
			s.acceptedSnapshotHeight = offeredSnapshot.Height
			s.acceptedSnapshotHash = make([]byte, len(offeredSnapshot.Hash))
			copy(s.acceptedSnapshotHash, offeredSnapshot.Hash)
			s.snapshotMutex.Unlock()

			s.logger.Info("restored accepted snapshot tracking from stored metadata",
				zap.Uint64("height", offeredSnapshot.Height),
				zap.String("hash", hex.EncodeToString(offeredSnapshot.Hash)))

			// Restore partial download progress to the console display
			downloadedChunks, err := s.countReconstructionChunks(int64(offeredSnapshot.Height))
			if err == nil && downloadedChunks > 0 {
				s.logger.Info("resuming state sync: chunks already on disk will be reused",
					zap.Uint64("height", offeredSnapshot.Height),
					zap.Int64("downloadedChunks", downloadedChunks),
					zap.Uint32("totalChunks", offeredSnapshot.Chunks))

				s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
					info = s.ensureStateSyncInfo(info, offeredSnapshot.Height, offeredSnapshot.Hash, offeredSnapshot.Chunks)
					info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_DOWNLOADING_CHUNKS
					info.DownloadedChunks = downloadedChunks
					return info
				})
			}
		}
	}

	if s.config.StateSync.Enable && !alreadySynced {
		rpcServers := s.config.StateSync.RPCServers
		s.logger.Info("state sync enabled", zap.Any("rpcservers", rpcServers))

		// CometBFT requires at least 2 rpc servers, but we can still get away with duplicating the same one
		if len(rpcServers) == 1 {
			rpcServers = append(rpcServers, rpcServers[0])
		}

		// Normalize servers to point to the comet RPC endpoint
		for i, server := range rpcServers {
			if !strings.HasSuffix(server, "/core/crpc") {
				rpcServers[i] = fmt.Sprintf("%s/core/crpc", server)
			}
		}

		latestBlockHeight, latestBlockHash, err := s.stateSyncLatestBlock(rpcServers)
		if err != nil {
			s.logger.Error("could not get latest block for state sync", zap.Error(err))
			s.ErrorProcess(ProcessStateABCI, fmt.Sprintf("could not get latest block for state sync: %v", err))
			return err // do not attempt to block sync if state sync is enabled but failed
		} else {
			s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
				if info == nil {
					info = &v1.GetStatusResponse_SyncInfo_StateSyncInfo{
						StartedAt: timestamppb.Now(),
					}
				}
				if info.StartedAt == nil {
					info.StartedAt = timestamppb.Now()
				}
				info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_STARTING
				info.ChunkFetchers = int64(s.config.StateSync.ChunkFetchers)
				return info
			})

			cometConfig.StateSync.Enable = true
			cometConfig.StateSync.RPCServers = rpcServers
			cometConfig.StateSync.TrustHeight = latestBlockHeight
			cometConfig.StateSync.TrustHash = latestBlockHash
			cometConfig.StateSync.ChunkFetchers = s.config.StateSync.ChunkFetchers
		}
	}

	node, err := nm.NewNode(
		ctx,
		cometConfig,
		pv,
		nodeKey,
		proxy.NewLocalClientCreator(s),
		nm.DefaultGenesisDocProviderFunc(cometConfig),
		cfg.DefaultDBProvider,
		nm.DefaultMetricsProvider(cometConfig.Instrumentation),
		nodeLogger,
	)

	if err != nil {
		s.logger.Error("error creating node", zap.Error(err))
		s.ErrorProcess(ProcessStateABCI, fmt.Sprintf("error creating node: %v", err))
		return fmt.Errorf("error creating node: %v", err)
	}

	s.node = node
	s.rpc = local.New(s.node)
	close(s.awaitRpcReady)
	s.logger.Info("rpc ready")

	s.logger.Info("core CometBFT node starting")

	if err := s.node.Start(); err != nil {
		s.logger.Error("cometbft failed to start", zap.Error(err))
		s.ErrorProcess(ProcessStateABCI, fmt.Sprintf("cometbft failed to start: %v", err))
		return err
	}

	s.RunningProcess(ProcessStateABCI)

	<-ctx.Done()
	s.SleepingProcess(ProcessStateABCI)

	err = s.node.Stop()
	if err != nil {
		s.ErrorProcess(ProcessStateABCI, fmt.Sprintf("error stopping node: %v", err))
		return err
	}

	s.CompleteProcess(ProcessStateABCI)
	return ctx.Err()
}

// Catch a DB-only restore before the handshake. CometBFT still validates the
// contents and handles normal crash recovery when both stores are present.
// isForeignChainBlock reports whether the latest block in PostgreSQL belongs to
// a different chain than the one this binary's genesis names. That is what a
// node looks like on its first start after moving to a new chain (the genesis
// rollover): its core tables still hold the old chain's state, while CometBFT
// starts from an empty data directory for the new chain ID.
//
// An empty chain_id is not treated as foreign. Only a positive identification
// of another chain justifies discarding core state.
func isForeignChainBlock(latest db.CoreBlock, genesisChainID string) bool {
	return latest.ChainID != "" && latest.ChainID != genesisChainID
}

// foreignChainResetStmt clears core's consensus state so a node moving to a new
// chain starts unsynced. It reuses the state-sync snapshot table set, which is
// exactly the core state a node needs to come up clean: a restore loads those
// tables, and a node that block-syncs instead must not replay the new chain on
// top of the old chain's validators, auth state or app hash. Tables outside the
// set -- mediorum's uploads, blob presence and the rest -- are left alone, as
// in a restore.
//
// core_db_migrations is kept. Clearing it would make the next startup re-run
// every core migration against tables that already exist.
func foreignChainResetStmt(existing []string) string {
	kept := make([]string, 0, len(existing))
	for _, t := range existing {
		if t != "core_db_migrations" {
			kept = append(kept, t)
		}
	}
	return truncateSnapshotTablesStmt(kept)
}

// resetForeignChainState clears the previous chain's core state, see
// isForeignChainBlock and foreignChainResetStmt.
//
// This replaces what the genesis-generation path used to do by running core's
// migrations down on any startup without a genesis file. That reset also fired
// when a restore brought PostgreSQL back without its CometBFT files, so it was
// removed, and checkCometDataFiles now refuses that case instead. A chain change
// is told apart from a restore by the chain ID on the stored blocks: a restore
// of this chain's state carries this chain's ID and still hits that check.
func (s *Server) resetForeignChainState(ctx context.Context, latest db.CoreBlock) error {
	s.logger.Warn("core tables hold another chain's state; clearing core consensus state to sync this chain",
		zap.String("found_chain_id", latest.ChainID),
		zap.Int64("found_height", latest.Height),
		zap.String("chain_id", s.config.GenesisFile.ChainID))

	rows, err := s.pool.Query(ctx, "SELECT tablename FROM pg_tables WHERE schemaname='public' ORDER BY tablename")
	if err != nil {
		return fmt.Errorf("listing tables to reset after chain change: %w", err)
	}
	existing, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("listing tables to reset after chain change: %w", err)
	}

	stmt := foreignChainResetStmt(existing)
	if stmt == "" {
		return errors.New("no core tables found to reset after chain change")
	}
	if _, err := s.pool.Exec(ctx, stmt); err != nil {
		return fmt.Errorf("resetting core state from chain %q: %w", latest.ChainID, err)
	}

	s.logger.Info("cleared previous chain's core state", zap.String("found_chain_id", latest.ChainID))
	return nil
}

func checkCometDataFiles(cometConfig *cfg.Config, appHeight int64) error {
	if appHeight == 0 {
		return nil
	}
	for _, name := range []string{"state.db", "blockstore.db"} {
		path := filepath.Join(cometConfig.DBDir(), name)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return fmt.Errorf("PostgreSQL contains block %d but CometBFT database %q is missing; restore PostgreSQL and the full chain data directory from a consistent backup taken with the node stopped", appHeight, path)
		} else if err != nil {
			return fmt.Errorf("checking CometBFT database %q: %w", path, err)
		}
	}
	return nil
}

func (s *Server) Info(ctx context.Context, info *abcitypes.InfoRequest) (*abcitypes.InfoResponse, error) {
	latest, err := s.db.GetLatestAppState(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		// Log the error and return a default response
		s.logger.Error("Error retrieving app state", zap.Error(err))
		return &abcitypes.InfoResponse{}, nil
	}

	s.logger.Info("app starting", zap.Int64("block", latest.BlockHeight), zap.String("app_hash", hex.EncodeToString(latest.AppHash)))

	res := &abcitypes.InfoResponse{
		LastBlockHeight:  latest.BlockHeight,
		LastBlockAppHash: latest.AppHash,
	}

	return res, nil
}

func (s *Server) Query(ctx context.Context, req *abcitypes.QueryRequest) (*abcitypes.QueryResponse, error) {
	return &abcitypes.QueryResponse{}, nil
}

func (s *Server) CheckTx(_ context.Context, check *abcitypes.CheckTxRequest) (*abcitypes.CheckTxResponse, error) {
	msg, err := s.isValidSignedTransaction(check.Tx)
	if err != nil {
		return &abcitypes.CheckTxResponse{Code: 1}, nil
	}
	if err := validateSignedTransactionForCheckTx(msg); err != nil {
		return &abcitypes.CheckTxResponse{Code: 1}, nil
	}

	return &abcitypes.CheckTxResponse{Code: abcitypes.CodeTypeOK}, nil
}

func (s *Server) InitChain(_ context.Context, chain *abcitypes.InitChainRequest) (*abcitypes.InitChainResponse, error) {
	return &abcitypes.InitChainResponse{}, nil
}

func (s *Server) PrepareProposal(ctx context.Context, proposal *abcitypes.PrepareProposalRequest) (*abcitypes.PrepareProposalResponse, error) {
	proposalTxs := [][]byte{}

	shouldProposeNewRollup := s.shouldProposeNewRollup(ctx, proposal.Height)
	if shouldProposeNewRollup {
		rollupTx, err := s.createRollupTx(ctx, proposal.Time, proposal.Height)
		if err != nil {
			s.logger.Error("Failed to create rollup transaction", zap.Error(err))
		} else {
			proposalTxs = append(proposalTxs, rollupTx)
		}
	}
	for _, mb := range proposal.Misbehavior {
		deregTx, err := s.createDeregisterTransaction(mb.Validator.Address)
		if err != nil {
			s.logger.Error("Failed to create deregistration transaction", zap.Error(err))
		} else {
			proposalTxs = append(proposalTxs, deregTx)
		}
	}

	// keep batch at 1000 even if sla rollup occurs
	batch := 1000
	if shouldProposeNewRollup {
		batch = batch - 1
	}

	txMemBatch := s.mempl.GetBatch(batch, proposal.Height)

	rules := s.config.Upgrades.RulesetAt(proposal.Height)
	authOverlay := s.newProposalAuthOverlay()

	type batchTx struct {
		tx    *MempoolTransaction
		bytes []byte
		hash  string
	}
	batchTxs := make([]batchTx, 0, len(txMemBatch))
	batchHashes := make([]string, 0, len(txMemBatch))
	for _, tx := range txMemBatch {
		var txBytes []byte
		var err error
		if tx.Txv2 != nil {
			txBytes, err = proto.Marshal(tx.Txv2)
		} else {
			txBytes, err = proto.Marshal(tx.Tx)
		}
		if err != nil {
			s.logger.Error("tx made it into prepare but couldn't be marshalled", zap.Error(err))
			continue
		}
		txHash := common.ToTxHashFromBytes(txBytes)
		batchTxs = append(batchTxs, batchTx{tx: tx, bytes: txBytes, hash: txHash})
		batchHashes = append(batchHashes, txHash)
	}

	// The mempool refuses committed txs on admission, but one can still be
	// admitted between a block's db commit and Commit's RemoveBatch.
	committed, err := s.committedTxHashes(ctx, batchHashes)
	if err != nil {
		s.logger.Error("could not check proposal txs for already committed txs", zap.Error(err))
		committed = map[string]struct{}{}
	}
	if len(committed) > 0 {
		dropped := make([]string, 0, len(committed))
		for h := range committed {
			dropped = append(dropped, h)
		}
		s.logger.Info("dropping already committed txs from proposal", zap.Strings("txs", dropped))
		s.mempl.RemoveBatch(dropped)
	}

	// Sequential on purpose: authOverlay carries each accepted tx's auth
	// effects forward so later txs in this proposal can depend on them.
	for _, btx := range batchTxs {
		if _, ok := committed[btx.hash]; ok {
			continue
		}
		tx, txBytes := btx.tx, btx.bytes
		if err := s.validateProposerPolicy(ctx, tx.Tx); err != nil {
			s.logger.Warn("proposer declined tx",
				zap.String("tx", btx.hash),
				zap.String("type", txTypeName(tx.Tx)),
				zap.Error(err))
			continue
		}
		valid, err := s.validateBlockTx(ctx, rules, authOverlay, proposal.Time, proposal.Height, proposal.Misbehavior, txBytes)
		if err != nil {
			s.logger.Error("tx made it into prepare but couldn't be validated", zap.Error(err))
			continue
		} else if !valid {
			// a rejected tx persists nowhere, so a bounded preview is the only
			// record of its contents; the full payload is capped because error
			// logs ship to Axiom (see txPayloadPreviewCap)
			var msg proto.Message = tx.Txv2
			if tx.Tx != nil {
				msg = tx.Tx
			}
			s.logger.Error("invalid tx made it into prepare",
				zap.String("tx", btx.hash),
				zap.String("type", txTypeName(tx.Tx)),
				zap.Int("size_bytes", len(txBytes)),
				zap.String("payload_preview", txPayloadPreview(msg)))
			continue
		}
		proposalTxs = append(proposalTxs, txBytes)
	}

	// CometBFT discards the entire proposal if the returned txs exceed
	// MaxTxBytes once per-tx proto framing is counted (types.Txs.Validate),
	// leaving the proposer unable to propose at all, so the response must
	// always fit the budget.
	return &abcitypes.PrepareProposalResponse{Txs: capProposalTxs(s.logger, proposalTxs, proposal.MaxTxBytes)}, nil
}

// proposalTxWireCost returns the bytes a tx consumes toward a proposal's
// MaxTxBytes budget: the tx itself plus the proto framing CometBFT counts
// when validating block data size (types.ComputeProtoSizeForTxs).
func proposalTxWireCost(txLen int) int64 {
	return 1 + int64(protowire.SizeBytes(txLen))
}

// capProposalTxs returns the longest prefix of txs that fits within the
// MaxTxBytes budget CometBFT allots to PrepareProposal, preserving order.
// A tx too large to ever fit any proposal is dropped so it does not block
// the txs queued behind it; it expires from the mempool once its deadline
// passes.
func capProposalTxs(logger *zap.Logger, txs [][]byte, maxTxBytes int64) [][]byte {
	if maxTxBytes <= 0 {
		return txs
	}
	remaining := maxTxBytes
	capped := make([][]byte, 0, len(txs))
	for i, tx := range txs {
		cost := proposalTxWireCost(len(tx))
		if cost > maxTxBytes {
			logger.Error("dropping tx larger than the proposal MaxTxBytes budget",
				zap.Int("tx_bytes", len(tx)),
				zap.Int64("max_tx_bytes", maxTxBytes))
			continue
		}
		if cost > remaining {
			logger.Warn("proposal MaxTxBytes budget reached; deferring remaining txs to a later block",
				zap.Int("included", len(capped)),
				zap.Int("deferred", len(txs)-i),
				zap.Int64("max_tx_bytes", maxTxBytes))
			return capped
		}
		remaining -= cost
		capped = append(capped, tx)
	}
	return capped
}

func (s *Server) validateProposerPolicy(ctx context.Context, tx *v1.SignedTransaction) error {
	if tx.GetPlays() != nil {
		return s.isValidPlayTransaction(ctx, tx)
	}
	return nil
}

func (s *Server) ProcessProposal(ctx context.Context, proposal *abcitypes.ProcessProposalRequest) (*abcitypes.ProcessProposalResponse, error) {
	valid, err := s.validateBlockTxs(ctx, proposal.Time, proposal.Height, proposal.Misbehavior, proposal.Txs)
	if err != nil {
		s.logger.Error("Reporting unknown proposal status due to validation error", zap.Error(err))
		return &abcitypes.ProcessProposalResponse{Status: abcitypes.PROCESS_PROPOSAL_STATUS_UNKNOWN}, err
	} else if !valid {
		return &abcitypes.ProcessProposalResponse{Status: abcitypes.PROCESS_PROPOSAL_STATUS_REJECT}, nil
	}
	return &abcitypes.ProcessProposalResponse{Status: abcitypes.PROCESS_PROPOSAL_STATUS_ACCEPT}, nil
}

func (s *Server) FinalizeBlock(ctx context.Context, req *abcitypes.FinalizeBlockRequest) (*abcitypes.FinalizeBlockResponse, error) {
	logger := s.logger
	state := s.abciState
	var txs = make([]*abcitypes.ExecTxResult, len(req.Txs))
	var validatorUpdatesMap = map[string]abcitypes.ValidatorUpdate{}

	// open in progres pg transaction
	s.startInProgressTx(ctx)

	if err := s.getDb().StoreBlock(ctx, db.StoreBlockParams{
		Height:    req.Height,
		Hash:      hex.EncodeToString(req.Hash),
		Proposer:  hex.EncodeToString(req.ProposerAddress),
		ChainID:   s.config.GenesisFile.ChainID,
		CreatedAt: s.db.ToPgxTimestamp(req.Time),
	}); err != nil {
		s.logger.Error("could not store block", zap.Error(err))
	}

	for i, tx := range req.Txs {
		signedTx, err := s.isValidSignedTransaction(tx)
		if err == nil {
			// set tx to ok and set to not okay later if error occurs
			txs[i] = &abcitypes.ExecTxResult{Code: abcitypes.CodeTypeOK}

			emitDeregistrationValidatorUpdate := s.deregistrationNeedsValidatorUpdate(ctx, signedTx)

			// Use raw transaction bytes for consistent hashing during block sync
			txhash := common.ToTxHashFromBytes(tx)
			finalizedTx, err := s.finalizeTransaction(ctx, req, signedTx, txhash, req.Height)
			if err != nil {
				s.logger.Error("error finalizing event", zap.Error(err))
				txs[i] = &abcitypes.ExecTxResult{Code: 2}
			} else if vr := signedTx.GetValidatorRegistration(); vr != nil { // TODO: delete legacy registration after chain rollover
				if vrAddr, update, ok := s.registeredNodeValidatorUpdate(ctx, vr.GetCometAddress(), vr.GetPubKey(), vr.GetPower()); ok {
					if _, ok := validatorUpdatesMap[vrAddr]; !ok {
						validatorUpdatesMap[vrAddr] = update
					}
				}
			} else if att := signedTx.GetAttestation(); att != nil && att.GetValidatorRegistration() != nil {
				vr := att.GetValidatorRegistration()
				if vrAddr, update, ok := s.registeredNodeValidatorUpdate(ctx, vr.GetCometAddress(), vr.GetPubKey(), vr.GetPower()); ok {
					if _, ok := validatorUpdatesMap[vrAddr]; !ok {
						validatorUpdatesMap[vrAddr] = update
					}
					if err := s.appendRegistrationToValidatorHistory(ctx, vr, req.Time, req.Height); err != nil {
						// do not halt on validator history
						s.logger.Error("failed to append registration event to validator history", zap.Error(err))
					}
				}
			} else if att := signedTx.GetAttestation(); att != nil && att.GetValidatorDeregistration() != nil {
				vr := att.GetValidatorDeregistration()
				vrPubKey := ed25519.PubKey(vr.GetPubKey())
				vrAddr := vrPubKey.Address().String()
				if emitDeregistrationValidatorUpdate {
					// intentionally override any existing updates
					validatorUpdatesMap[vrAddr] = abcitypes.ValidatorUpdate{
						Power:       int64(0),
						PubKeyBytes: vr.PubKey,
						PubKeyType:  "ed25519",
					}
				}
				if err := s.appendDeregistrationToValidatorHistory(ctx, vr, req.Time, req.Height); err != nil {
					// do not halt on validator history
					s.logger.Error("failed to append deregistration event to validator history", zap.Error(err))
				}
			} else if vd := signedTx.GetValidatorDeregistration(); vd != nil { // TODO: delete legacy deregistration after chain rollover
				vdPubKey := ed25519.PubKey(vd.GetPubKey())
				vdAddr := vdPubKey.Address().String()
				if emitDeregistrationValidatorUpdate {
					// intentionally override any existing updates
					validatorUpdatesMap[vdAddr] = abcitypes.ValidatorUpdate{
						Power:       int64(0),
						PubKeyBytes: vd.PubKey,
						PubKeyType:  "ed25519",
					}
				}
			}

			if err := s.getDb().StoreTransaction(ctx, db.StoreTransactionParams{
				BlockID:     req.Height,
				Index:       int32(i),
				TxHash:      txhash,
				Transaction: tx,
				CreatedAt:   s.db.ToPgxTimestamp(req.Time),
			}); err != nil {
				s.logger.Error("failed to store transaction", zap.Error(err))
			}

			if err := s.persistTxStat(ctx, finalizedTx, txhash, req.Height, req.Time); err != nil {
				// don't halt consensus on this
				s.logger.Error("failed to persist tx stat", zap.Error(err))
			}

			// set finalized txs in finalize step to remove from mempool during commit step
			// always append to finalized even in error conditions to be removed from mempool
			state.finalizedTxs = append(state.finalizedTxs, txhash)
		} else {
			// could be v2 transaction
			v2Tx, err := s.isValidV2Transaction(tx)
			if err == nil {
				txs[i] = &abcitypes.ExecTxResult{Code: abcitypes.CodeTypeOK}
				// Use raw transaction bytes for consistent hashing during block sync
				txhash := common.ToTxHashFromBytes(tx)

				// finalize v2 transaction and get receipt data
				err = s.withBlockSavepoint(ctx, func(ctx context.Context) error {
					return s.finalizeV2Transaction(ctx, req, v2Tx, txhash)
				})
				if err != nil {
					s.logger.Error("failed to finalize v2 transaction", zap.String("txhash", txhash), zap.Error(err))
					txs[i] = &abcitypes.ExecTxResult{Code: 2}
				}

				if err := s.getDb().StoreTransaction(ctx, db.StoreTransactionParams{
					BlockID:     req.Height,
					Index:       int32(i),
					TxHash:      txhash,
					Transaction: tx,
					CreatedAt:   s.db.ToPgxTimestamp(req.Time),
				}); err != nil {
					s.logger.Error("failed to store transaction", zap.String("txhash", txhash), zap.Error(err))
				}

				state.finalizedTxs = append(state.finalizedTxs, txhash)
				continue
			}

			logger.Error("invalid transaction index", zap.Int("index", i))
			txs[i] = &abcitypes.ExecTxResult{Code: 1}
		}
	}

	s.syncPoS(ctx, req.Hash, req.Height)

	nextAppHash := s.serializeAppState([]byte{}, req.GetTxs())

	if err := s.getDb().UpsertAppState(ctx, db.UpsertAppStateParams{
		BlockHeight: req.Height,
		AppHash:     nextAppHash,
	}); err != nil {
		s.logger.Error("error upserting app state", zap.Error(err))
	}

	// increment number of proposed blocks for sla auditor
	addr := cometbfttypes.Address(req.ProposerAddress).String()
	if err := s.getDb().UpsertSlaRollupReport(ctx, addr); err != nil {
		s.logger.Error(
			"Error attempting to increment blocks proposed by node",
			zap.String("address", addr),
			zap.Error(err),
		)
	}

	// routine every hundredth block to remove expired txs
	// run in separate goroutine to not affect consensus time
	hundredthBlock := req.Height%100 == 0
	if hundredthBlock {
		go s.mempl.RemoveExpiredTransactions(req.Height)
	}

	validatorUpdates := make(abcitypes.ValidatorUpdates, 0, len(validatorUpdatesMap))
	for _, vu := range validatorUpdatesMap {
		validatorUpdates = append(validatorUpdates, vu)
	}

	resp := &abcitypes.FinalizeBlockResponse{
		TxResults: txs,
		AppHash:   nextAppHash,
	}

	if validatorUpdates.Len() > 0 {
		resp.ValidatorUpdates = validatorUpdates
	}

	s.logger.Info("block finalized", zap.Int64("height", req.Height), zap.Int("txs", len(req.Txs)))

	return resp, nil
}

func (s *Server) Commit(ctx context.Context, commit *abcitypes.CommitRequest) (*abcitypes.CommitResponse, error) {
	state := s.abciState

	if err := s.commitInProgressTx(ctx); err != nil {
		s.logger.Error("failure to commit tx", zap.Error(err))
		return &abcitypes.CommitResponse{}, err
	}

	// rm txs from mempool
	s.mempl.RemoveBatch(state.finalizedTxs)
	// broadcast txs to subscribers
	for _, txhash := range state.finalizedTxs {
		s.txPubsub.Publish(ctx, txhash, struct{}{})
	}
	// reset abci finalized txs
	state.finalizedTxs = []string{}

	resp := &abcitypes.CommitResponse{}

	if h := s.calculateLowestRetainHeight(ctx); h > 0 {
		state.lastRetainHeight = h
		resp.RetainHeight = h
	}

	return resp, nil
}

func (s *Server) ListSnapshots(_ context.Context, snapshots *abcitypes.ListSnapshotsRequest) (*abcitypes.ListSnapshotsResponse, error) {
	storedSnapshots, err := s.getStoredSnapshots()
	if err != nil {
		return nil, err
	}

	availableSnapshots := make([]*abcitypes.Snapshot, len(storedSnapshots))
	for i, snapshot := range storedSnapshots {
		availableSnapshots[i] = &abcitypes.Snapshot{
			Height:   snapshot.Height,
			Hash:     snapshot.Hash,
			Format:   snapshot.Format,
			Chunks:   snapshot.Chunks,
			Metadata: snapshot.Metadata,
		}
	}

	return &abcitypes.ListSnapshotsResponse{Snapshots: availableSnapshots}, nil
}

func (s *Server) LoadSnapshotChunk(_ context.Context, chunk *abcitypes.LoadSnapshotChunkRequest) (*abcitypes.LoadSnapshotChunkResponse, error) {
	chunkData, err := s.GetChunkByHeight(int64(chunk.Height), int(chunk.Chunk))
	if err != nil {
		s.logger.Error("failed to get chunk", zap.Uint64("height", chunk.Height), zap.Uint32("chunk", chunk.Chunk), zap.Error(err))
		return nil, err
	}

	return &abcitypes.LoadSnapshotChunkResponse{Chunk: chunkData}, nil
}

func (s *Server) OfferSnapshot(_ context.Context, req *abcitypes.OfferSnapshotRequest) (*abcitypes.OfferSnapshotResponse, error) {
	s.snapshotMutex.Lock()
	defer s.snapshotMutex.Unlock()

	// If we've already accepted a snapshot, check if CometBFT is re-offering the
	// same one (resume) or a different one (previous snapshot failed verification).
	if s.acceptedSnapshotHeight != 0 {
		if req.Snapshot.Height != s.acceptedSnapshotHeight {
			// CometBFT is offering a different snapshot, which means the previously
			// accepted one failed (e.g. consensus params verification error). Clear
			// the old state so we can accept the new snapshot.
			s.logger.Info("clearing previous snapshot state: CometBFT offered a new snapshot",
				zap.Uint64("previous_height", s.acceptedSnapshotHeight),
				zap.Uint64("new_height", req.Snapshot.Height))
			s.acceptedSnapshotHeight = 0
			s.acceptedSnapshotHash = nil
		}
		// Check hash matches too
		if !bytes.Equal(req.Snapshot.Hash, s.acceptedSnapshotHash) {
			s.logger.Info("rejecting snapshot: hash mismatch",
				zap.Uint64("height", req.Snapshot.Height),
				zap.String("offered_hash", hex.EncodeToString(req.Snapshot.Hash)),
				zap.String("accepted_hash", hex.EncodeToString(s.acceptedSnapshotHash)))
			return &abcitypes.OfferSnapshotResponse{
				Result: abcitypes.OFFER_SNAPSHOT_RESULT_REJECT,
			}, nil
		}
		// Same snapshot - restore progress and accept it
		// Update the stored metadata with the new offer (in case sender changed)
		if err := s.StoreOfferedSnapshot(req.Snapshot); err != nil {
			s.logger.Warn("failed to update stored snapshot metadata", zap.Error(err))
		}

		height := int64(req.Snapshot.Height)
		downloadedChunks, err := s.countReconstructionChunks(height)
		if err != nil {
			s.logger.Warn("failed to count existing chunks", zap.Int64("height", height), zap.Error(err))
			downloadedChunks = 0
		}

		phase := v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_STARTING
		if downloadedChunks > 0 {
			s.logger.Info("restoring state sync progress from existing chunks (re-offered snapshot)",
				zap.Int64("height", height),
				zap.Int64("downloadedChunks", downloadedChunks),
				zap.Uint32("totalChunks", req.Snapshot.Chunks),
				zap.Int64("remainingChunks", int64(req.Snapshot.Chunks)-downloadedChunks))
			phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_DOWNLOADING_CHUNKS
		}

		s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
			info = s.ensureStateSyncInfo(info, req.Snapshot.Height, req.Snapshot.Hash, req.Snapshot.Chunks)
			info.Phase = phase
			info.DownloadedChunks = downloadedChunks
			return info
		})

		return &abcitypes.OfferSnapshotResponse{
			Result: abcitypes.OFFER_SNAPSHOT_RESULT_ACCEPT,
		}, nil
	}

	// First snapshot, validate and accept it
	err := s.StoreOfferedSnapshot(req.Snapshot)
	if err != nil {
		return &abcitypes.OfferSnapshotResponse{
			Result: abcitypes.OFFER_SNAPSHOT_RESULT_REJECT,
		}, nil
	}

	// Track the accepted snapshot
	s.acceptedSnapshotHeight = req.Snapshot.Height
	s.acceptedSnapshotHash = make([]byte, len(req.Snapshot.Hash))
	copy(s.acceptedSnapshotHash, req.Snapshot.Hash)

	// Check if we already have chunks for this snapshot (e.g., after timeout/rejection or hot reload)
	height := int64(req.Snapshot.Height)
	downloadedChunks, err := s.countReconstructionChunks(height)
	if err != nil {
		s.logger.Warn("failed to count existing chunks", zap.Int64("height", height), zap.Error(err))
		downloadedChunks = 0
	}

	phase := v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_STARTING
	if downloadedChunks > 0 {
		s.logger.Info("restoring state sync progress from existing chunks",
			zap.Int64("height", height),
			zap.Int64("downloadedChunks", downloadedChunks),
			zap.Uint32("totalChunks", req.Snapshot.Chunks),
			zap.Int64("remainingChunks", int64(req.Snapshot.Chunks)-downloadedChunks))
		phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_DOWNLOADING_CHUNKS
	}

	s.logger.Info("accepted snapshot for state sync",
		zap.Uint64("height", req.Snapshot.Height),
		zap.String("hash", hex.EncodeToString(req.Snapshot.Hash)),
		zap.Uint32("chunks", req.Snapshot.Chunks),
		zap.Int64("existingChunks", downloadedChunks))

	s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
		info = s.ensureStateSyncInfo(info, req.Snapshot.Height, req.Snapshot.Hash, req.Snapshot.Chunks)
		info.Phase = phase
		info.DownloadedChunks = downloadedChunks
		return info
	})

	return &abcitypes.OfferSnapshotResponse{
		Result: abcitypes.OFFER_SNAPSHOT_RESULT_ACCEPT,
	}, nil
}

func (s *Server) ApplySnapshotChunk(_ context.Context, req *abcitypes.ApplySnapshotChunkRequest) (*abcitypes.ApplySnapshotChunkResponse, error) {
	s.logger.Debug("ApplySnapshotChunk called",
		zap.Uint32("chunkIndex", req.Index),
		zap.String("sender", req.Sender),
		zap.Int("chunkSize", len(req.Chunk)))

	offeredSnapshot, err := s.GetOfferedSnapshot()
	if err != nil {
		s.logger.Error("GetOfferedSnapshot failed", zap.Error(err), zap.Uint32("chunkIndex", req.Index))
		return &abcitypes.ApplySnapshotChunkResponse{
			Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_RETRY,
		}, nil
	}

	offeredMetadata := &Metadata{}
	if err := json.Unmarshal(offeredSnapshot.Metadata, offeredMetadata); err != nil {
		s.logger.Error("failed to unmarshal metadata", zap.Error(err), zap.Uint32("chunkIndex", req.Index))
		return &abcitypes.ApplySnapshotChunkResponse{
			Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_REJECT_SNAPSHOT,
		}, nil
	}

	if offeredMetadata.ChainID != s.config.GenesisFile.ChainID {
		s.logger.Error("chain ID mismatch",
			zap.String("offered", offeredMetadata.ChainID),
			zap.String("expected", s.config.GenesisFile.ChainID),
			zap.Uint32("chunkIndex", req.Index))
		return &abcitypes.ApplySnapshotChunkResponse{
			Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_REJECT_SNAPSHOT,
		}, nil
	}

	// Validate sender matches the offered snapshot metadata
	// However, if we've already accepted this snapshot (by height/hash), we allow chunks from any sender
	// This handles the case where after hot reload, CometBFT fetches chunks from different peers
	s.snapshotMutex.Lock()
	acceptedHeight := s.acceptedSnapshotHeight
	acceptedHash := s.acceptedSnapshotHash
	s.snapshotMutex.Unlock()

	senderMismatch := !strings.EqualFold(offeredMetadata.Sender, req.Sender)
	if senderMismatch {
		// If we've already accepted this snapshot (height and hash match), allow chunks from any sender
		// The snapshot is already validated by height and hash, so sender is just metadata
		hashMatches := acceptedHash != nil && bytes.Equal(acceptedHash, offeredSnapshot.Hash)
		if acceptedHeight == offeredSnapshot.Height && hashMatches {
			s.logger.Debug("sender mismatch but snapshot already accepted, accepting chunk from different sender",
				zap.String("offered", offeredMetadata.Sender),
				zap.String("request", req.Sender),
				zap.Uint32("chunkIndex", req.Index),
				zap.Uint64("height", offeredSnapshot.Height))
			// Update metadata with new sender for future chunks
			offeredMetadata.Sender = req.Sender
			updatedMetadata, err := json.Marshal(offeredMetadata)
			if err == nil {
				offeredSnapshot.Metadata = updatedMetadata
				if err := s.StoreOfferedSnapshot(offeredSnapshot); err != nil {
					s.logger.Warn("failed to update snapshot metadata with new sender", zap.Error(err))
				}
			}
		} else {
			// Snapshot not yet accepted or hash mismatch, reject sender mismatch
			s.logger.Warn("sender mismatch, retrying",
				zap.String("offered", offeredMetadata.Sender),
				zap.String("request", req.Sender),
				zap.Uint32("chunkIndex", req.Index),
				zap.Uint64("acceptedHeight", acceptedHeight),
				zap.Uint64("offeredHeight", offeredSnapshot.Height),
				zap.Bool("hashMatches", hashMatches))
			return &abcitypes.ApplySnapshotChunkResponse{
				Result:        abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_RETRY,
				RejectSenders: []string{req.Sender},
			}, nil
		}
	}

	height := int64(offeredSnapshot.Height)
	totalChunks := int(offeredSnapshot.Chunks)
	chunkIndex := int(req.Index)

	// Check if chunk already exists - if so, skip storing but still update progress
	chunkAlreadyExists := s.chunkExists(height, chunkIndex)
	if chunkAlreadyExists {
		s.logger.Debug("chunk already exists, skipping store",
			zap.Int64("height", height),
			zap.Int("chunkIndex", chunkIndex),
			zap.Int("totalChunks", totalChunks))
	} else {
		// Store the chunk on disk
		err = s.StoreChunkForReconstruction(height, chunkIndex, req.Chunk)
		if err != nil {
			s.logger.Error("failed to store chunk", zap.Int("index", chunkIndex), zap.Error(err))
			return &abcitypes.ApplySnapshotChunkResponse{
				Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_RETRY,
			}, nil
		}
		s.logger.Info("snapshot chunk stored",
			zap.Int64("height", height),
			zap.Int("chunkIndex", chunkIndex),
			zap.Int("totalChunks", totalChunks))
	}

	if downloaded, err := s.countReconstructionChunks(height); err != nil {
		s.logger.Warn("failed to count snapshot chunks", zap.Int64("height", height), zap.Error(err))
	} else {
		s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
			info = s.ensureStateSyncInfo(info, offeredSnapshot.Height, offeredSnapshot.Hash, offeredSnapshot.Chunks)
			info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_DOWNLOADING_CHUNKS
			info.DownloadedChunks = downloaded
			return info
		})
	}

	// Check if all chunks are now present on disk
	if s.haveAllChunks(uint64(height), totalChunks) {
		s.logger.Info("all snapshot chunks received, beginning reassembly and restore", zap.Int64("height", height))

		s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
			info = s.ensureStateSyncInfo(info, offeredSnapshot.Height, offeredSnapshot.Hash, offeredSnapshot.Chunks)
			info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_RECONSTRUCTING_CHUNKS
			info.DownloadedChunks = int64(totalChunks)
			return info
		})

		if err := s.ReassemblePgDump(height); err != nil {
			s.logger.Error("failed to reassemble pg_dump", zap.Error(err))
			return &abcitypes.ApplySnapshotChunkResponse{
				Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_RETRY,
			}, nil
		}

		s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
			info = s.ensureStateSyncInfo(info, offeredSnapshot.Height, offeredSnapshot.Hash, offeredSnapshot.Chunks)
			info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_RESTORING_PG_DUMP
			info.DownloadedChunks = int64(totalChunks)
			return info
		})

		if err := s.RestoreDatabase(height); err != nil {
			s.logger.Error("failed to restore database", zap.Error(err))
			return &abcitypes.ApplySnapshotChunkResponse{
				Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_RETRY,
			}, nil
		}

		if err := s.CleanupStateSync(); err != nil {
			// don't need to fail the snapshot chunk if cleanup fails
			s.logger.Warn("failed to cleanup state sync", zap.Error(err))
		}

		// Clear the accepted snapshot tracking since we've completed state sync
		s.snapshotMutex.Lock()
		s.acceptedSnapshotHeight = 0
		s.acceptedSnapshotHash = nil
		s.snapshotMutex.Unlock()

		s.logger.Info("state sync completed, cleared snapshot tracking", zap.Int64("height", height))

		s.updateStateSyncInfo(func(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
			info = s.ensureStateSyncInfo(info, offeredSnapshot.Height, offeredSnapshot.Hash, offeredSnapshot.Chunks)
			info.Phase = v1.GetStatusResponse_SyncInfo_StateSyncInfo_PHASE_COMPLETED
			info.CompletedAt = timestamppb.Now()
			info.DownloadedChunks = int64(totalChunks)
			return info
		})

		// Clear state sync info once block sync takes over.
		s.clearStateSyncInfo()

		return &abcitypes.ApplySnapshotChunkResponse{
			Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_ACCEPT,
		}, nil
	}

	return &abcitypes.ApplySnapshotChunkResponse{
		Result: abcitypes.APPLY_SNAPSHOT_CHUNK_RESULT_ACCEPT,
	}, nil
}

func (s *Server) ensureStateSyncInfo(info *v1.GetStatusResponse_SyncInfo_StateSyncInfo, height uint64, hash []byte, chunks uint32) *v1.GetStatusResponse_SyncInfo_StateSyncInfo {
	if info == nil {
		info = &v1.GetStatusResponse_SyncInfo_StateSyncInfo{
			StartedAt: timestamppb.Now(),
		}
	}

	if info.StartedAt == nil {
		info.StartedAt = timestamppb.Now()
	}

	info.Snapshot = &v1.SnapshotMetadata{
		Height:     int64(height),
		Hash:       hex.EncodeToString(hash),
		ChunkCount: int64(chunks),
		ChainId:    s.config.GenesisFile.ChainID,
	}
	info.ChunkFetchers = int64(s.config.StateSync.ChunkFetchers)

	return info
}

func (s *Server) ExtendVote(_ context.Context, extend *abcitypes.ExtendVoteRequest) (*abcitypes.ExtendVoteResponse, error) {
	return &abcitypes.ExtendVoteResponse{}, nil
}

func (s *Server) VerifyVoteExtension(_ context.Context, verify *abcitypes.VerifyVoteExtensionRequest) (*abcitypes.VerifyVoteExtensionResponse, error) {
	return &abcitypes.VerifyVoteExtensionResponse{}, nil
}

func (s *Server) registeredNodeValidatorUpdate(ctx context.Context, cometAddress string, pubKey []byte, power int64) (string, abcitypes.ValidatorUpdate, bool) {
	if cometAddress == "" {
		return "", abcitypes.ValidatorUpdate{}, false
	}
	// legacy registrations are not shape checked, so the pubkey can be any length
	if len(pubKey) != ed25519.PubKeySize {
		return "", abcitypes.ValidatorUpdate{}, false
	}

	node, err := s.getDb().GetRegisteredNodeByCometAddress(ctx, cometAddress)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", abcitypes.ValidatorUpdate{}, false
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Error("failed to check validator state before registration update", zap.String("comet_address", cometAddress), zap.Error(err))
		}
		return "", abcitypes.ValidatorUpdate{}, false
	}
	if node.Jailed {
		return "", abcitypes.ValidatorUpdate{}, false
	}

	vrPubKey := ed25519.PubKey(pubKey)
	vrAddr := vrPubKey.Address().String()
	if !strings.EqualFold(vrAddr, node.CometAddress) {
		if s.logger != nil {
			s.logger.Error("registration validator update does not match app state", zap.String("comet_address", cometAddress), zap.String("pubkey_address", vrAddr))
		}
		return "", abcitypes.ValidatorUpdate{}, false
	}
	return vrAddr, abcitypes.ValidatorUpdate{
		Power:       power,
		PubKeyBytes: pubKey,
		PubKeyType:  "ed25519",
	}, true
}

func (s *Server) deregistrationNeedsValidatorUpdate(ctx context.Context, tx *v1.SignedTransaction) bool {
	var cometAddress string

	if att := tx.GetAttestation(); att != nil {
		if dereg := att.GetValidatorDeregistration(); dereg != nil {
			cometAddress = dereg.GetCometAddress()
		}
	} else if dereg := tx.GetValidatorDeregistration(); dereg != nil {
		cometAddress = dereg.GetCometAddress()
	}

	if cometAddress == "" {
		return false
	}

	node, err := s.getDb().GetRegisteredNodeByCometAddress(ctx, cometAddress)
	if errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Error("failed to check validator state before deregistration", zap.String("comet_address", cometAddress), zap.Error(err))
		}
		return false
	}

	return !node.Jailed
}

//////////////////////////////////
//// Utility Methods for ABCI ////
//////////////////////////////////

// returns in current postgres tx for this block
func (s *Server) getDb() *db.Queries {
	return s.db.WithTx(s.abciState.onGoingBlock)
}

func (s *Server) startInProgressTx(ctx context.Context) error {
	dbTx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}

	s.abciState.onGoingBlock = dbTx
	return nil
}

// withBlockSavepoint runs fn inside a savepoint on the block's pg transaction,
// pointing getDb() at the savepoint for the duration of the call. On error only
// the savepoint rolls back: a failed tx finalization must not abort the block's
// pg transaction, or every later statement in the block (and the final commit)
// fails with it. If no block transaction is open, fn runs directly.
func (s *Server) withBlockSavepoint(ctx context.Context, fn func(context.Context) error) error {
	if s.abciState == nil || s.abciState.onGoingBlock == nil {
		return fn(ctx)
	}

	parentTx := s.abciState.onGoingBlock
	savepoint, err := parentTx.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin block savepoint: %w", err)
	}

	s.abciState.onGoingBlock = savepoint
	defer func() {
		s.abciState.onGoingBlock = parentTx
	}()

	if err := fn(ctx); err != nil {
		if rollbackErr := savepoint.Rollback(ctx); rollbackErr != nil {
			return fmt.Errorf("%w; rollback block savepoint: %v", err, rollbackErr)
		}
		return err
	}

	if err := savepoint.Commit(ctx); err != nil {
		return fmt.Errorf("commit block savepoint: %w", err)
	}
	return nil
}

// commits the current tx that's finished indexing
func (s *Server) commitInProgressTx(ctx context.Context) error {
	state := s.abciState
	if state.onGoingBlock != nil {
		err := state.onGoingBlock.Commit(ctx)
		if err != nil {
			if errors.Is(err, pgx.ErrTxClosed) {
				state.onGoingBlock = nil
				return nil
			}
			return err
		}
		state.onGoingBlock = nil
	}
	return nil
}

func (s *Server) isValidSignedTransaction(tx []byte) (*v1.SignedTransaction, error) {
	var msg v1.SignedTransaction
	if err := proto.Unmarshal(tx, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

func validateSignedTransactionForCheckTx(msg *v1.SignedTransaction) error {
	if msg == nil {
		return fmt.Errorf("transaction is nil")
	}
	if msg.Transaction == nil {
		return fmt.Errorf("transaction has no body")
	}

	switch msg.Transaction.(type) {
	case *v1.SignedTransaction_ManageEntityMigration:
		// Migration transactions are written directly into the genesis block
		// range by genesis-writer and are never submitted through the mempool.
		// They are deliberately processed by a relaxed handler set that skips
		// checks which cannot hold during a replay, so accepting one from a peer
		// would let anyone write entity state under those relaxed rules —
		// including, since the indexer takes created_at from their metadata, an
		// arbitrary timestamp. Rejecting here closes mempool submission without
		// touching FinalizeBlock, which is how the genesis blocks themselves are
		// replayed.
		return fmt.Errorf("manage entity migration transactions cannot be submitted")
	case *v1.SignedTransaction_ValidatorRegistration:
		return fmt.Errorf("legacy validator registrations cannot be submitted")
	case *v1.SignedTransaction_Plays:
		if err := validatePlayTransactionShape(msg); err != nil {
			return err
		}
	case *v1.SignedTransaction_StorageProof:
		sp := msg.GetStorageProof()
		if len(sp.ProverAddresses) == 0 {
			return fmt.Errorf("storage proof has no prover addresses")
		}
		if sp.Address == "" {
			return fmt.Errorf("storage proof has no prover address")
		}
		if sp.Height == 0 {
			return fmt.Errorf("storage proof has no height")
		}
	case *v1.SignedTransaction_StorageProofVerification:
		spv := msg.GetStorageProofVerification()
		if spv.Height == 0 {
			return fmt.Errorf("storage proof verification has no height")
		}
		if len(spv.Proof) == 0 {
			return fmt.Errorf("storage proof verification has no proof")
		}
	case *v1.SignedTransaction_Attestation:
		att := msg.GetAttestation()
		if att.GetValidatorRegistration() == nil && att.GetValidatorDeregistration() == nil {
			return fmt.Errorf("attestation has no body")
		}
	case *v1.SignedTransaction_MediorumOperation:
		if err := validateMediorumOperationShape(msg.GetMediorumOperation()); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) isValidV2Transaction(tx []byte) (*v1beta1.Transaction, error) {
	var msg v1beta1.Transaction
	err := proto.Unmarshal(tx, &msg)
	if err != nil {
		return nil, err
	}

	// check tx header info
	if msg.Envelope == nil || msg.Envelope.Header == nil {
		return nil, fmt.Errorf("transaction envelope header is nil")
	}
	header := msg.Envelope.Header
	if header.ChainId != s.config.GenesisFile.ChainID {
		return nil, fmt.Errorf("invalid chain id: %s", header.ChainId)
	}

	if header.Expiration < s.cache.currentHeight.Load() {
		return nil, fmt.Errorf("transaction expired")
	}

	return &msg, nil
}

func (s *Server) validateBlockTxs(ctx context.Context, blockTime time.Time, blockHeight int64, misbehavior []abcitypes.Misbehavior, txs [][]byte) (bool, error) {
	rules := s.config.Upgrades.RulesetAt(blockHeight)
	authOverlay := s.newProposalAuthOverlay()
	for _, tx := range txs {
		valid, err := s.validateBlockTx(ctx, rules, authOverlay, blockTime, blockHeight, misbehavior, tx)
		if err != nil {
			return false, err
		} else if !valid {
			return false, nil
		}
	}
	return true, nil
}

// validateBlockTx validates a single proposal transaction. authOverlay is
// shared across the proposal's transactions in order, so a ManageEntity tx
// may rely on the auth effects of an earlier tx in the same proposal; a
// rejected tx contributes nothing to it.
func (s *Server) validateBlockTx(ctx context.Context, rules config.Rules, authOverlay authStore, blockTime time.Time, blockHeight int64, misbehavior []abcitypes.Misbehavior, tx []byte) (bool, error) {
	signedTx, err := s.isValidSignedTransaction(tx)
	if err != nil {
		// check if the tx is a v2 transaction
		v2Tx, err := s.isValidV2Transaction(tx)
		if err != nil {
			s.logger.Error("Invalid block: unrecognized transaction type")
			return false, nil
		}
		if err := s.validateV2Transaction(ctx, blockHeight, v2Tx); err != nil {
			s.logger.Error("Invalid block: invalid v2 tx", zap.Error(err))
			return false, nil
		}
		return true, nil
	}

	switch signedTx.Transaction.(type) {
	case *v1.SignedTransaction_Plays:
	case *v1.SignedTransaction_ManageEntity:
		if rules.AuthEnforced {
			if err := s.validateManageEntityAuth(ctx, rules, authOverlay, signedTx.GetManageEntity()); err != nil {
				if !authRejected(err) {
					// A store failure means this node cannot tell; surface it
					// so ProcessProposal reports unknown instead of voting
					// invalid on a possibly valid proposal.
					return false, err
				}
				s.logger.Error("Invalid block: unauthorized manage entity tx", zap.Error(err))
				return false, nil
			}
		}
	case *v1.SignedTransaction_ManageEntityMigration:
		if rules.AuthEnforced {
			// Migration txs are replayed from the genesis block range via
			// FinalizeBlock and never pass through proposal validation there;
			// one appearing in a live proposal is a peer trying to write
			// entity state under the relaxed replay rules.
			s.logger.Error("Invalid block: manage entity migration tx in live proposal")
			return false, nil
		}
	case *v1.SignedTransaction_Attestation:
		if err := s.isValidAttestation(ctx, signedTx, blockHeight); err != nil {
			s.logger.Error("Invalid block: invalid attestation tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_ValidatorRegistration:
		// Proposals are not re-validated on replay, so blocks that already
		// carry legacy registrations still apply; new ones never get in.
		s.logger.Error("Invalid block: legacy validator registration tx")
		return false, nil
	case *v1.SignedTransaction_ValidatorDeregistration:
		if err := s.isValidDeregisterMisbehavingNodeTx(signedTx, misbehavior); err != nil {
			s.logger.Error("Invalid block: invalid deregister node tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_SlaRollup:
		if valid, err := s.isValidRollup(ctx, blockTime, blockHeight, signedTx.GetSlaRollup()); err != nil {
			s.logger.Error("Invalid block: error validating sla rollup", zap.Error(err))
			return false, err
		} else if !valid {
			s.logger.Error("Invalid block: invalid rollup")
			return false, nil
		}
	case *v1.SignedTransaction_StorageProof:
		if err := s.isValidStorageProofTx(ctx, signedTx, blockHeight, false); err != nil {
			s.logger.Error("Invalid block: invalid storage proof tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_StorageProofVerification:
		if err := s.isValidStorageProofVerificationTx(ctx, signedTx, blockHeight); err != nil {
			s.logger.Error("Invalid block: invalid storage proof verification tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_Release:
		if err := s.isValidReleaseTx(ctx, signedTx); err != nil {
			s.logger.Error("Invalid block: invalid release tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_Reward:
		if err := s.isValidRewardTransaction(ctx, signedTx, blockHeight); err != nil {
			s.logger.Error("Invalid block: invalid reward tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_ContentAttestation:
		// Block validity must match what a binary predating this type decides:
		// the switch has no default case, so an unrecognized transaction falls
		// through and the block is valid. Rejecting pre-gate would make
		// upgraded validators vote down proposals un-upgraded ones accept — a
		// fork any peer could trigger during a rolling deploy.
		//
		// Mempool admission still refuses them. That is local policy rather
		// than block validity, so nodes may differ there safely.
		if rules.ContentAuthEnforced {
			if err := s.isValidContentAttestation(ctx, signedTx); err != nil {
				if !authRejected(err) {
					// A store failure means this node cannot tell; surface it
					// so ProcessProposal reports unknown instead of voting
					// invalid on a possibly valid proposal.
					return false, err
				}
				s.logger.Error("Invalid block: invalid content attestation tx", zap.Error(err))
				return false, nil
			}
		}
	case *v1.SignedTransaction_FileUpload:
		if err := s.isValidFileUpload(ctx, signedTx); err != nil {
			s.logger.Error("Invalid block: invalid file upload tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_RewardPool:
		if err := s.isValidRewardPoolTransaction(ctx, signedTx, blockHeight); err != nil {
			s.logger.Error("Invalid block: invalid reward pool tx", zap.Error(err))
			return false, nil
		}
	case *v1.SignedTransaction_MediorumOperation:
		if err := s.isValidMediorumOperationTx(ctx, signedTx); err != nil {
			s.logger.Error("Invalid block: invalid mediorum operation tx", zap.Error(err))
			return false, nil
		}
	}
	return true, nil
}

func (s *Server) validateV1Transaction(ctx context.Context, currentHeight int64, signedTx *v1.SignedTransaction) error {
	switch signedTx.Transaction.(type) {
	case *v1.SignedTransaction_Attestation:
		att := signedTx.GetAttestation()
		if att == nil {
			return errors.New("empty attestation tx")
		}
		// Admission is local policy, so the signature bound applies before the
		// domain upgrade activates. Full validation cannot: it would refuse
		// transactions a peer predating the gate admits.
		if err := s.boundAttestationSignatures(att); err != nil {
			return err
		}
		if s.config.Upgrades.RulesetAt(currentHeight + 1).AttestationDomainEnforced {
			return s.isValidAttestation(ctx, signedTx, currentHeight+1)
		}
		return nil
	case *v1.SignedTransaction_Plays:
		return s.isValidPlayTransaction(ctx, signedTx)
	case *v1.SignedTransaction_ManageEntity:
		// The mempool admits transactions for the next block, so resolve the
		// ruleset one height ahead.
		rules := s.config.Upgrades.RulesetAt(currentHeight + 1)
		if rules.AuthEnforced {
			return s.validateManageEntityAuth(ctx, rules, s.newProposalAuthOverlay(), signedTx.GetManageEntity())
		}
		return nil
	case *v1.SignedTransaction_Reward:
		return s.isValidRewardTransaction(ctx, signedTx, currentHeight)
	case *v1.SignedTransaction_RewardPool:
		return s.isValidRewardPoolTransaction(ctx, signedTx, currentHeight)
	case *v1.SignedTransaction_MediorumOperation:
		if err := validateMediorumOperationSubmissionSize(signedTx.GetMediorumOperation()); err != nil {
			return err
		}
		return s.isValidMediorumOperationTx(ctx, signedTx)
	case *v1.SignedTransaction_ContentAttestation:
		// Validate at admission, not only at proposal: anyone can submit a bogus
		// attestation, and they would otherwise occupy mempool space until a
		// proposer drops them.
		if !s.config.Upgrades.RulesetAt(currentHeight + 1).ContentAuthEnforced {
			return errors.New("content attestations are not accepted before content auth is active")
		}
		return s.isValidContentAttestation(ctx, signedTx)
	default:
		// For other transaction types, no validation needed during SendTransaction
		return nil
	}
}

func (s *Server) finalizeTransaction(ctx context.Context, req *abcitypes.FinalizeBlockRequest, msg *v1.SignedTransaction, txHash string, blockHeight int64) (proto.Message, error) {
	// ignore error for now as not all clients are sending signatures yet
	_, sender, _ := common.TxHashRecover(txHash, msg.Signature)
	misbehavior := req.Misbehavior
	switch t := msg.Transaction.(type) {
	case *v1.SignedTransaction_Plays:
		return s.finalizePlayTransaction(ctx, msg)
	case *v1.SignedTransaction_ManageEntity:
		return s.finalizeManageEntity(ctx, msg, blockHeight)
	case *v1.SignedTransaction_ManageEntityMigration:
		return s.finalizeManageEntityMigration(ctx, msg)
	case *v1.SignedTransaction_Attestation:
		return s.finalizeAttestation(ctx, msg, req.Height)
	case *v1.SignedTransaction_ValidatorRegistration:
		return s.finalizeLegacyRegisterNode(ctx, msg, blockHeight)
	case *v1.SignedTransaction_ValidatorDeregistration:
		return s.finalizeDeregisterMisbehavingNode(ctx, msg, misbehavior)
	case *v1.SignedTransaction_SlaRollup:
		return s.finalizeSlaRollup(ctx, msg, txHash)
	case *v1.SignedTransaction_StorageProof:
		return s.finalizeStorageProof(ctx, msg, blockHeight)
	case *v1.SignedTransaction_StorageProofVerification:
		return s.finalizeStorageProofVerification(ctx, msg, blockHeight)
	case *v1.SignedTransaction_Release:
		return s.finalizeRelease(ctx, msg, txHash)
	case *v1.SignedTransaction_Reward:
		return s.finalizeRewardTransaction(ctx, req, msg.GetReward(), txHash, sender)
	case *v1.SignedTransaction_RewardPool:
		return s.finalizeRewardPoolTransaction(ctx, req, msg.GetRewardPool(), txHash, 0)
	case *v1.SignedTransaction_ContentAttestation:
		return s.finalizeContentAttestation(ctx, msg, txHash, req.Height)
	case *v1.SignedTransaction_FileUpload:
		return s.finalizeFileUpload(ctx, msg, txHash, req.Height)
	case *v1.SignedTransaction_MediorumOperation:
		return s.finalizeMediorumOperation(ctx, msg, txHash)
	default:
		return nil, fmt.Errorf("unhandled proto event: %v %T", msg, t)
	}
}

func (s *Server) persistTxStat(ctx context.Context, tx proto.Message, txhash string, height int64, blockTime time.Time) error {
	if tx == nil {
		return nil
	}
	if err := s.getDb().InsertTxStat(ctx, db.InsertTxStatParams{
		TxType:      GetProtoTypeName(tx),
		TxHash:      txhash,
		BlockHeight: height,
		CreatedAt: pgtype.Timestamp{
			Time:  blockTime,
			Valid: true,
		},
	}); err != nil {
		s.logger.Error("error inserting tx stat", zap.Error(err))
	}
	return nil
}

func (s *Server) serializeAppState(prevHash []byte, txs [][]byte) []byte {
	var combinedHash []byte

	combinedHash = append(combinedHash, prevHash...)

	for _, tx := range txs {
		combinedHash = append(combinedHash, tx...)
	}

	newAppHashBytes := sha256.Sum256(combinedHash)
	return newAppHashBytes[:]
}

func setupNodeLogger() *common.Logger {
	var slogLevel slog.Level
	switch env.String("OPENAUDIO_LOG_LEVEL") {
	case "debug":
		slogLevel = slog.LevelDebug
	case "info":
		slogLevel = slog.LevelInfo
	case "warn":
		slogLevel = slog.LevelWarn
	case "error":
		slogLevel = slog.LevelError
	default:
		slogLevel = slog.LevelInfo
	}

	return common.NewLogger(&slog.HandlerOptions{Level: slogLevel})
}
