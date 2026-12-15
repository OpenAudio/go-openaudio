package mirror

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	corev1 "github.com/OpenAudio/go-openaudio/pkg/api/core/v1"
	"github.com/OpenAudio/go-openaudio/pkg/api/core/v1/v1connect"
	"go.uber.org/zap"
)

// A forward reaches only the nodes it is sent to: ForwardTransaction admits a
// transaction to that node's mempool without relaying it, and CometBFT's own
// mempool gossip is off. A validator the mirror does not forward to therefore
// proposes blocks without the mirror's transactions, and the mirror waits
// through each of them. Discovery keeps every registered validator in the
// forward set as validators join, without an operator restart.
//
// Discovered nodes are best effort. Each has its own queue and worker, so it
// still sees transactions in the mirror's order, but Forward neither waits for
// it nor reports its errors: a slow or broken validator the operator did not
// list must not stall or halt the mirror. The operator's -target nodes keep
// their behavior: Forward waits for them and reports their first error.

const (
	// discoveredQueueSize bounds transactions waiting for one discovered node.
	// A node that falls this far behind drops transactions until it catches up;
	// they still reach the chain through the other validators.
	discoveredQueueSize = 1000
	// discoveredForwardTimeout bounds one forward to a discovered node, so a
	// hung node only backs up its own queue.
	discoveredForwardTimeout = 10 * time.Second
)

type discoveredNode struct {
	url    string
	client v1connect.CoreServiceClient
	queue  chan *corev1.SignedTransaction
	cancel context.CancelFunc

	// failing and dropping are touched only by the worker and by Forward
	// under ConnectTarget.mu respectively; they suppress repeated log lines.
	failing  bool
	dropping bool
}

func (n *discoveredNode) run(ctx context.Context, chainID string, logger *zap.Logger) {
	for {
		select {
		case <-ctx.Done():
			return
		case tx := <-n.queue:
			fctx, cancel := context.WithTimeout(ctx, discoveredForwardTimeout)
			_, err := n.client.ForwardTransaction(fctx, connect.NewRequest(&corev1.ForwardTransactionRequest{
				Transaction: tx,
				ChainId:     chainID,
			}))
			cancel()
			if ctx.Err() != nil {
				return
			}
			// A refusal is the transaction's business, not the node's: it may
			// only be waiting on a dependency still in flight. Anything else
			// means the node is not taking forwards.
			if err != nil && connect.CodeOf(err) != connect.CodeInvalidArgument {
				if !n.failing {
					logger.Warn("discovered validator is not accepting forwards", zap.String("node", n.url), zap.Error(err))
					n.failing = true
				}
			} else if n.failing {
				logger.Info("discovered validator is accepting forwards again", zap.String("node", n.url))
				n.failing = false
			}
		}
	}
}

// normalizeNodeURL makes two spellings of one endpoint compare equal.
func normalizeNodeURL(u string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u), "/"))
}

// enqueueDiscovered hands tx to every discovered node without waiting.
func (t *ConnectTarget) enqueueDiscovered(tx *corev1.SignedTransaction) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, n := range t.discovered {
		select {
		case n.queue <- tx:
			if n.dropping {
				t.logger.Info("discovered validator caught up, forwarding again", zap.String("node", n.url))
				n.dropping = false
			}
		default:
			if !n.dropping {
				t.logger.Warn("discovered validator is too far behind, dropping forwards to it", zap.String("node", n.url))
				n.dropping = true
			}
		}
	}
}

// Discovered lists the validators added by discovery, sorted.
func (t *ConnectTarget) Discovered() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.discovered))
	for u := range t.discovered {
		out = append(out, u)
	}
	sort.Strings(out)
	return out
}

// Discover reads the primary node's registered validators and brings the
// discovered set in line with it: it adds the ones neither listed nor already
// discovered, and stops forwarding to ones no longer registered. Listed nodes
// are never touched. ctx bounds the request; workers run until Close or until
// their node is dropped.
func (t *ConnectTarget) Discover(ctx context.Context) error {
	endpoints, err := t.registeredNodes(ctx)
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, e := range endpoints {
		u := normalizeNodeURL(e)
		if u == "" || t.listed[u] {
			continue
		}
		want[u] = true
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	for u, n := range t.discovered {
		if !want[u] {
			n.cancel()
			delete(t.discovered, u)
			t.logger.Info("validator no longer registered, stopped forwarding to it", zap.String("node", u))
		}
	}
	for u := range want {
		if _, ok := t.discovered[u]; ok {
			continue
		}
		wctx, cancel := context.WithCancel(context.Background())
		n := &discoveredNode{
			url:    u,
			client: v1connect.NewCoreServiceClient(t.client, u),
			queue:  make(chan *corev1.SignedTransaction, discoveredQueueSize),
			cancel: cancel,
		}
		t.discovered[u] = n
		go n.run(wctx, t.chainID, t.logger)
		t.logger.Info("discovered validator, forwarding to it", zap.String("node", u))
	}
	return nil
}

// RunDiscovery calls Discover now and then every interval until ctx ends. A
// failed lookup keeps the current set.
func (t *ConnectTarget) RunDiscovery(ctx context.Context, interval time.Duration) {
	discover := func() {
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := t.Discover(dctx); err != nil && ctx.Err() == nil {
			t.logger.Warn("validator discovery failed, keeping the current set", zap.Error(err))
		}
	}
	discover()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			discover()
		}
	}
}

// Close stops every discovered node's worker.
func (t *ConnectTarget) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	for u, n := range t.discovered {
		n.cancel()
		delete(t.discovered, u)
	}
}

// registeredNodes reads GET <primary>/core/nodes: {"data": ["https://...", ...]}.
func (t *ConnectTarget) registeredNodes(ctx context.Context) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.primaryURL+"/core/nodes", nil)
	if err != nil {
		return nil, err
	}
	res, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return nil, fmt.Errorf("GET /core/nodes: %s: %s", res.Status, strings.TrimSpace(string(b)))
	}
	var body struct {
		Data []string `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("GET /core/nodes: %w", err)
	}
	return body.Data, nil
}
