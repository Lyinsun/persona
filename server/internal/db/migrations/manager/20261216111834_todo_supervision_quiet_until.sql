-- Expand-only: an agent may declare a bounded quiet window in report_to_supervisor
-- ("no output until <time>"); the stalled/stuck watch stays quiet inside it and the
-- server caps the horizon. Nullable so N-1 managers continue reading and writing
-- todo_supervision unchanged.
ALTER TABLE todo_supervision ADD COLUMN IF NOT EXISTS quiet_until timestamptz;
