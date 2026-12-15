package mirror

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"go.uber.org/zap"
)

const usage = `Usage: openaudio mirror -source <old-chain node> -target <new-chain node>[,<node>...] [flags]

Replays the old chain's ManageEntity and Plays transactions onto the new chain,
in block order, exactly once. Run it in its own container next to a node:

  docker run -d --name mirror -v /path/to/mirror:/data/mirror <image> mirror \
    -source https://creatornode.audius.co \
    -target https://audius.rickyrombo.com,https://v.audius.rickyrombo.com \
    -start-height 34654625

The source must serve /core/crpc (a state sync RPC node). Each target gets
every transaction, in the same order. The mirror also reads the first target's
registered validators (GET /core/nodes) every -discover-interval and forwards
to any it was not given, so a validator that joins later is not left proposing
blocks without the mirror's transactions. Validators found this way are best
effort: the mirror neither waits for them nor halts on their errors.

The mirror follows the source block by block: every transaction from one block
commits before the next block is read. GET /status reports any source block
whose transactions were split across more than one target block.

On a refused write the mirror halts and keeps serving its status. Investigate,
then restart the container to retry from the saved cursor. To pass over that
one transaction instead, restart with -skip-tx <hash> (the hash is in the halt
reason). The mirror skips only the transactions named, and lists each on
/status as it passes it.

With -attest-key-file, a track refused because another user already holds a
claim on its audio is answered instead of halted on, when the track's own
upload (looked up on -upload-source) holds that same original file: the
mirror attests the upload's cids for the track's user, signed with that
registered node's key, and retries the track. Each attestation is listed on
/status.

With -resign-plays, each Plays envelope is re-signed with that same key before
it is forwarded. The target admits plays only from its own registered nodes,
and most old-chain plays were recorded by nodes not yet registered there. The
plays themselves are unchanged; the forwarded tx gets a new hash.

Flags:
`

// Main runs the mirror command and returns the process exit code.
func Main(args []string) int {
	fs := flag.NewFlagSet("mirror", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), usage)
		fs.PrintDefaults()
	}
	source := fs.String("source", "", "old-chain node URL; its CometBFT RPC is read at <url>/core/crpc")
	targets := fs.String("target", "", "comma-separated new-chain validator URLs; the first answers status and lookups")
	sourceChain := fs.String("source-chain-id", "audius-mainnet-alpha-beta", "chain ID the source must serve")
	targetChain := fs.String("target-chain-id", "audius-mainnet-beta", "chain ID the target must serve, stamped on every forward")
	startHeight := fs.Int64("start-height", 0, "first source block to mirror, used only when no cursor is saved")
	stateFile := fs.String("state-file", "/data/mirror/cursor.json", "where the cursor is saved")
	statusAddr := fs.String("status-addr", ":8091", "address for the GET /status endpoint; empty disables it")
	maxInflight := fs.Int("max-inflight", 500, "transactions submitted but not yet committed")
	commitTimeout := fs.Int64("commit-timeout-blocks", 12, "target blocks to wait for a commit before resubmitting once")
	startupWait := fs.Int64("startup-wait-blocks", 12, "target blocks to wait on startup so a previous run's transactions settle")
	poll := fs.Duration("poll-interval", time.Second, "wait between rounds when there is nothing to do")
	skipTx := fs.String("skip-tx", "", "comma-separated hashes of transactions to pass over, after investigating a halt; nothing else is ever skipped")
	attestKeyFile := fs.String("attest-key-file", "", "file holding a registered node's hex private key; enables attesting a refused track's own upload")
	discoverInterval := fs.Duration("discover-interval", time.Minute, "how often to read the first target's registered validators and forward to any not in -target; 0 turns discovery off")
	resignPlays := fs.Bool("resign-plays", false, "re-sign each Plays envelope with the -attest-key-file key, so plays recorded by nodes the target has not registered are admitted")
	uploadSource := fs.String("upload-source", "", "storage node whose GET /uploads/<id> vouches for a track's upload; defaults to -source")
	dryRun := fs.Int64("dry-run-blocks", 0, "read this many source blocks from -start-height, report what would be mirrored, submit nothing, and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *source == "" || *targets == "" {
		fs.Usage()
		return 2
	}

	logger, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "logger: %v\n", err)
		return 1
	}
	defer logger.Sync() //nolint:errcheck

	httpClient := &http.Client{Timeout: 30 * time.Second}
	target, err := NewConnectTarget(*targetChain, splitList(*targets), httpClient)
	if err != nil {
		logger.Error("target", zap.Error(err))
		return 2
	}
	target.SetLogger(logger)
	defer target.Close()

	if *resignPlays && *attestKeyFile == "" {
		logger.Error("-resign-plays needs -attest-key-file")
		return 2
	}
	var attester *Attester
	var playSigner *ecdsa.PrivateKey
	if *attestKeyFile != "" {
		key, err := LoadAttestKey(*attestKeyFile)
		if err != nil {
			logger.Error("attest key", zap.Error(err))
			return 2
		}
		if *resignPlays {
			playSigner = key
		}
		uploads := *uploadSource
		if uploads == "" {
			uploads = *source
		}
		attester = NewAttester(key, NewHTTPUploads(uploads, httpClient))
		logger.Info("attesting refused tracks' own uploads", zap.String("as", attester.Address()), zap.String("upload_source", uploads))
	}

	m := New(Config{
		SourceChainID:       *sourceChain,
		TargetChainID:       *targetChain,
		StartHeight:         *startHeight,
		MaxInflight:         *maxInflight,
		CommitTimeoutBlocks: *commitTimeout,
		StartupWaitBlocks:   *startupWait,
		PollInterval:        *poll,
		SkipTx:              splitList(*skipTx),
		Attester:            attester,
		PlaySigner:          playSigner,
	}, NewCometSource(*source, httpClient), target, FileCursor{Path: *stateFile}, logger)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if *dryRun > 0 {
		if *startHeight <= 0 {
			logger.Error("-dry-run-blocks needs -start-height")
			return 2
		}
		r, err := DryRun(ctx, NewCometSource(*source, httpClient), target, *sourceChain, *startHeight, *dryRun)
		if r != nil {
			out, _ := json.MarshalIndent(r, "", "  ")
			fmt.Println(string(out))
		}
		if err != nil {
			logger.Error("dry run failed", zap.Error(err))
			return 1
		}
		if len(r.HashMismatches) > 0 {
			return 1
		}
		return 0
	}

	if *statusAddr != "" {
		srv := &http.Server{Addr: *statusAddr, Handler: statusHandler(m), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("status server", zap.Error(err))
			}
		}()
		defer srv.Close()
	}

	if *discoverInterval > 0 {
		go target.RunDiscovery(ctx, *discoverInterval)
	}

	if err := m.Init(ctx); err != nil {
		logger.Error("mirror init failed", zap.Error(err))
		return 1
	}
	if skips := splitList(*skipTx); len(skips) > 0 {
		logger.Warn("operator-requested skips configured", zap.Strings("skip_tx", skips))
	}
	logger.Info("mirror starting",
		zap.String("source", *source), zap.Strings("targets", splitList(*targets)),
		zap.String("source_chain_id", *sourceChain), zap.String("target_chain_id", *targetChain))

	err = m.Run(ctx)
	var halt *HaltError
	if errors.As(err, &halt) {
		// Stay up so the status endpoint keeps reporting why, until the
		// operator stops the container.
		<-ctx.Done()
		return 1
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("mirror stopped", zap.Error(err))
		return 1
	}
	return 0
}

func statusHandler(m *Mirror) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		st := m.LiveStatus(ctx)
		w.Header().Set("Content-Type", "application/json")
		if st.Halted {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(st)
	})
	return mux
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
