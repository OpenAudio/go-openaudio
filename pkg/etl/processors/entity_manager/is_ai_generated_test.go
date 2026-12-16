package entity_manager

import (
	"context"
	"testing"
)

func TestTrackIsAIGenerated(t *testing.T) {
	pool := setupTestDB(t)
	ctx := context.Background()
	uid := int64(UserIDOffset + 1)
	tid := int64(TrackIDOffset + 92)
	seedUser(t, pool, uid, "0xaimark", "aimarkowner")

	read := func() bool {
		t.Helper()
		var v bool
		if err := pool.QueryRow(ctx, `SELECT is_ai_generated FROM tracks WHERE track_id=$1 AND is_current=true`, tid).Scan(&v); err != nil {
			t.Fatalf("query: %v", err)
		}
		return v
	}
	update := func(meta string) {
		t.Helper()
		mustHandle(t, TrackUpdate(), buildParams(t, pool, EntityTypeTrack, ActionUpdate, uid, tid, "0xAiMark", meta))
	}

	mustHandle(t, TrackCreate(), buildParams(t, pool, EntityTypeTrack, ActionCreate, uid, tid, "0xAiMark",
		`{"owner_id":3000001,"title":"Synth Dream","is_ai_generated":true}`))
	if !read() {
		t.Fatalf("create: is_ai_generated = false, want true")
	}

	// Omitting the key leaves the artist's mark alone.
	update(`{"title":"Synth Dream v2"}`)
	if !read() {
		t.Fatalf("omitted: is_ai_generated = false, want true")
	}

	update(`{"is_ai_generated":false}`)
	if read() {
		t.Fatalf("cleared: is_ai_generated = true, want false")
	}

	// A track created without the key defaults to false.
	tid2 := int64(TrackIDOffset + 93)
	mustHandle(t, TrackCreate(), buildParams(t, pool, EntityTypeTrack, ActionCreate, uid, tid2, "0xAiMark",
		`{"owner_id":3000001,"title":"Human Made"}`))
	var v bool
	if err := pool.QueryRow(ctx, `SELECT is_ai_generated FROM tracks WHERE track_id=$1 AND is_current=true`, tid2).Scan(&v); err != nil {
		t.Fatalf("query: %v", err)
	}
	if v {
		t.Fatalf("default: is_ai_generated = true, want false")
	}
}
