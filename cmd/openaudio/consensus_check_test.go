package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConsensusCheckSlowHealthBody(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int
		delay     time.Duration
		healthy   bool
	}{
		{"80 percent accepts slow body", 80, 4 * time.Second, true},
		{"80 percent still times out", 80, time.Minute, false},
		{"66 percent keeps original deadline", 66, 4 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"core":{"live":true},"storage":`)
				w.(http.Flusher).Flush()
				select {
				case <-time.After(tc.delay):
					io.WriteString(w, `{}}`)
				case <-r.Context().Done():
				}
			}))
			defer server.Close()

			result := checkNodeHealth(context.Background(), []string{server.URL}, tc.threshold)[0]
			if result.Healthy != tc.healthy {
				t.Fatalf("got %+v, want healthy=%t", result, tc.healthy)
			}
		})
	}
}
