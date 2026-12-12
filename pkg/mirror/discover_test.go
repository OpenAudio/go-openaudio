package mirror

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	corev1 "github.com/OpenAudio/go-openaudio/pkg/api/core/v1"
	"github.com/OpenAudio/go-openaudio/pkg/api/core/v1/v1connect"
	"github.com/stretchr/testify/require"
)

// recordingNode remembers the request ids it was forwarded, in order.
type recordingNode struct {
	v1connect.UnimplementedCoreServiceHandler
	delay time.Duration
	err   error

	mu  sync.Mutex
	ids []string
}

func (n *recordingNode) ForwardTransaction(ctx context.Context, req *connect.Request[corev1.ForwardTransactionRequest]) (*connect.Response[corev1.ForwardTransactionResponse], error) {
	time.Sleep(n.delay)
	n.mu.Lock()
	n.ids = append(n.ids, req.Msg.GetTransaction().GetRequestId())
	n.mu.Unlock()
	if n.err != nil {
		return nil, n.err
	}
	return connect.NewResponse(&corev1.ForwardTransactionResponse{}), nil
}

func (n *recordingNode) got() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.ids...)
}

// registry serves a node's connect API plus GET /core/nodes from a list the
// test can change.
type registry struct {
	mu    sync.Mutex
	nodes []string
}

func (r *registry) set(urls ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nodes = urls
}

func serveNode(t *testing.T, n v1connect.CoreServiceHandler, reg *registry) string {
	t.Helper()
	mux := http.NewServeMux()
	path, h := v1connect.NewCoreServiceHandler(n)
	mux.Handle(path, h)
	if reg != nil {
		mux.HandleFunc("/core/nodes", func(w http.ResponseWriter, _ *http.Request) {
			reg.mu.Lock()
			defer reg.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string][]string{"data": reg.nodes})
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newTarget(t *testing.T, urls ...string) *ConnectTarget {
	t.Helper()
	target, err := NewConnectTarget("test-chain", urls, http.DefaultClient)
	require.NoError(t, err)
	t.Cleanup(target.Close)
	return target
}

func tx(id int) *corev1.SignedTransaction {
	return &corev1.SignedTransaction{RequestId: strconv.Itoa(id)}
}

func TestDiscoverForwardsToRegisteredValidatorsInOrder(t *testing.T) {
	reg := &registry{}
	primary := &recordingNode{}
	joined := &recordingNode{}
	primaryURL := serveNode(t, primary, reg)
	joinedURL := serveNode(t, joined, nil)
	// The registry spells the listed node differently; it must not be added twice.
	reg.set(strings.ToUpper(primaryURL)+"/", joinedURL)

	target := newTarget(t, primaryURL)
	require.NoError(t, target.Discover(context.Background()))
	require.Equal(t, []string{normalizeNodeURL(joinedURL)}, target.Discovered())

	var want []string
	for i := range 50 {
		require.NoError(t, target.Forward(context.Background(), tx(i)))
		want = append(want, strconv.Itoa(i))
	}
	require.Equal(t, want, primary.got())
	require.Eventually(t, func() bool { return len(joined.got()) == len(want) }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, want, joined.got())
}

func TestDiscoveredValidatorNeitherStallsNorHaltsForward(t *testing.T) {
	reg := &registry{}
	primaryURL := serveNode(t, &recordingNode{}, reg)
	slow := &recordingNode{delay: 500 * time.Millisecond}
	broken := &recordingNode{err: connect.NewError(connect.CodeUnimplemented, errors.New("404 Not Found"))}
	reg.set(serveNode(t, slow, nil), serveNode(t, broken, nil))

	target := newTarget(t, primaryURL)
	require.NoError(t, target.Discover(context.Background()))
	require.Len(t, target.Discovered(), 2)

	start := time.Now()
	for i := range 3 {
		require.NoError(t, target.Forward(context.Background(), tx(i)))
	}
	require.Less(t, time.Since(start), 500*time.Millisecond)
	require.Eventually(t, func() bool { return len(broken.got()) == 3 }, 5*time.Second, 10*time.Millisecond)
}

func TestListedTargetErrorsStillReported(t *testing.T) {
	refused := connect.NewError(connect.CodeInvalidArgument, errors.New("refused"))
	reg := &registry{}
	primaryURL := serveNode(t, &recordingNode{err: refused}, reg)
	reg.set(serveNode(t, &recordingNode{}, nil))

	target := newTarget(t, primaryURL)
	require.NoError(t, target.Discover(context.Background()))
	err := target.Forward(context.Background(), tx(1))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDiscoverDropsDeregisteredValidators(t *testing.T) {
	reg := &registry{}
	primaryURL := serveNode(t, &recordingNode{}, reg)
	leaving := &recordingNode{}
	leavingURL := serveNode(t, leaving, nil)
	reg.set(leavingURL)

	target := newTarget(t, primaryURL)
	require.NoError(t, target.Discover(context.Background()))
	require.NoError(t, target.Forward(context.Background(), tx(1)))
	require.Eventually(t, func() bool { return len(leaving.got()) == 1 }, 5*time.Second, 10*time.Millisecond)

	reg.set()
	require.NoError(t, target.Discover(context.Background()))
	require.Empty(t, target.Discovered())
	require.NoError(t, target.Forward(context.Background(), tx(2)))
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, []string{"1"}, leaving.got())
}

func TestFailedDiscoveryKeepsCurrentSet(t *testing.T) {
	reg := &registry{}
	mux := http.NewServeMux()
	path, h := v1connect.NewCoreServiceHandler(&recordingNode{})
	mux.Handle(path, h)
	var down bool
	var mu sync.Mutex
	joinedURL := serveNode(t, &recordingNode{}, nil)
	reg.set(joinedURL)
	mux.HandleFunc("/core/nodes", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if down {
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]string{"data": reg.nodes})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	target := newTarget(t, srv.URL)
	require.NoError(t, target.Discover(context.Background()))
	mu.Lock()
	down = true
	mu.Unlock()
	require.Error(t, target.Discover(context.Background()))
	require.Equal(t, []string{normalizeNodeURL(joinedURL)}, target.Discovered())
}
