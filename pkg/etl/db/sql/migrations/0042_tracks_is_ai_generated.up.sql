-- The artist marked the track as AI-generated at upload or edit.
ALTER TABLE tracks ADD COLUMN IF NOT EXISTS is_ai_generated boolean NOT NULL DEFAULT false;
