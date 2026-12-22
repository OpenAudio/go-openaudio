package entity_manager

import (
	"context"
	"testing"
)

func TestSave_TxType(t *testing.T) {
	h := Save()
	if h.EntityType() != EntityTypeAny {
		t.Errorf("EntityType() = %q, want %q", h.EntityType(), EntityTypeAny)
	}
	if h.Action() != ActionSave {
		t.Errorf("Action() = %q, want %q", h.Action(), ActionSave)
	}
}

func TestSave_Track_Success(t *testing.T) {
	pool := setupTestDB(t)
	uid := int64(UserIDOffset + 1)
	tid := int64(TrackIDOffset + 1)
	seedUser(t, pool, uid, "0xsaver", "saver")
	seedUser(t, pool, UserIDOffset+2, "0xtrackowner", "trackowner")
	seedTrack(t, pool, tid, UserIDOffset+2)

	meta := `{"type":"track"}`
	params := buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", meta)
	mustHandle(t, Save(), params)

	var isDelete bool
	err := pool.QueryRow(context.Background(),
		"SELECT is_delete FROM saves WHERE user_id = $1 AND save_item_id = $2 AND is_current = true",
		uid, tid).Scan(&isDelete)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if isDelete {
		t.Error("expected is_delete = false")
	}
}

func TestSave_RejectsDuplicate(t *testing.T) {
	pool := setupTestDB(t)
	uid := int64(UserIDOffset + 1)
	tid := int64(TrackIDOffset + 2)
	seedUser(t, pool, uid, "0xsaver", "saver")
	seedUser(t, pool, UserIDOffset+2, "0xtrackowner", "trackowner")
	seedTrack(t, pool, tid, UserIDOffset+2)

	meta := `{"type":"track"}`
	mustHandle(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", meta))
	mustReject(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", meta), "already exists")
}

func TestUnsave_Success(t *testing.T) {
	pool := setupTestDB(t)
	uid := int64(UserIDOffset + 1)
	tid := int64(TrackIDOffset + 3)
	seedUser(t, pool, uid, "0xsaver", "saver")
	seedUser(t, pool, UserIDOffset+2, "0xtrackowner", "trackowner")
	seedTrack(t, pool, tid, UserIDOffset+2)

	meta := `{"type":"track"}`
	mustHandle(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", meta))
	mustHandle(t, Unsave(), buildParams(t, pool, EntityTypeTrack, ActionUnsave, uid, tid, "0xSaver", meta))

	var isDelete bool
	err := pool.QueryRow(context.Background(),
		"SELECT is_delete FROM saves WHERE user_id = $1 AND save_item_id = $2 AND is_current = true",
		uid, tid).Scan(&isDelete)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if !isDelete {
		t.Error("expected is_delete = true")
	}
}

func TestUnsave_RejectsNoActiveSave(t *testing.T) {
	pool := setupTestDB(t)
	uid := int64(UserIDOffset + 1)
	tid := int64(TrackIDOffset + 4)
	seedUser(t, pool, uid, "0xsaver", "saver")
	seedUser(t, pool, UserIDOffset+2, "0xtrackowner", "trackowner")
	seedTrack(t, pool, tid, UserIDOffset+2)

	meta := `{"type":"track"}`
	mustReject(t, Unsave(), buildParams(t, pool, EntityTypeTrack, ActionUnsave, uid, tid, "0xSaver", meta), "no active save")
}

func TestSave_TrackTimestamp(t *testing.T) {
	pool := setupTestDB(t)
	uid := int64(UserIDOffset + 1)
	seedUser(t, pool, uid, "0xsaver", "saver")
	seedUser(t, pool, UserIDOffset+2, "0xowner", "owner")

	savedAt := func(t *testing.T, itemID int64) *int64 {
		t.Helper()
		var seconds *int64
		if err := pool.QueryRow(context.Background(),
			"SELECT track_timestamp_s FROM saves WHERE user_id = $1 AND save_item_id = $2 AND is_current = true",
			uid, itemID).Scan(&seconds); err != nil {
			t.Fatalf("query: %v", err)
		}
		return seconds
	}
	ptr := func(v int64) *int64 { return &v }

	for i, tc := range []struct {
		name string
		meta string
		want *int64
	}{
		{"absent", `{"type":"track"}`, nil},
		{"start of track", `{"type":"track","track_timestamp_s":0}`, ptr(0)},
		{"mid track", `{"type":"track","track_timestamp_s":83}`, ptr(83)},
		{"negative", `{"type":"track","track_timestamp_s":-4}`, nil},
		{"too large", `{"type":"track","track_timestamp_s":99999999999}`, nil},
		{"not a number", `{"type":"track","track_timestamp_s":"83"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tid := int64(TrackIDOffset + 100 + i)
			seedTrack(t, pool, tid, UserIDOffset+2)
			mustHandle(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", tc.meta))
			got := savedAt(t, tid)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("track_timestamp_s = %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("cleared by unsave and replaced by the next save", func(t *testing.T) {
		tid := int64(TrackIDOffset + 200)
		seedTrack(t, pool, tid, UserIDOffset+2)
		mustHandle(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", `{"track_timestamp_s":30}`))
		mustHandle(t, Unsave(), buildParams(t, pool, EntityTypeTrack, ActionUnsave, uid, tid, "0xSaver", `{}`))
		if got := savedAt(t, tid); got != nil {
			t.Errorf("after unsave: track_timestamp_s = %d, want NULL", *got)
		}
		mustHandle(t, Save(), buildParams(t, pool, EntityTypeTrack, ActionSave, uid, tid, "0xSaver", `{"track_timestamp_s":75}`))
		if got := savedAt(t, tid); got == nil || *got != 75 {
			t.Errorf("after saving again: track_timestamp_s = %v, want 75", got)
		}
	})
}
