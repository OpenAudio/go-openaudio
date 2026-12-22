-- How far into the track, in seconds, the listener was when they saved it.
-- NULL when the track wasn't playing, and for every save made before this.
ALTER TABLE saves ADD COLUMN IF NOT EXISTS track_timestamp_s integer;
