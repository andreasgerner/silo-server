-- +goose Up
-- Widen the per-node backend enum without changing any stored overrides.
ALTER TABLE public.stream_nodes DROP CONSTRAINT stream_nodes_hw_accel_override_check;
ALTER TABLE public.stream_nodes
    ADD CONSTRAINT stream_nodes_hw_accel_override_check
        CHECK (hw_accel_override IN ('auto', 'qsv', 'vaapi', 'nvenc', 'videotoolbox', 'rkmpp', 'none'));

-- +goose Down
-- Only RKMPP overrides must change on downgrade: restore inheritance and
-- release their environment lock before restoring the previous CHECK.
-- Take the table lock before changing rows to avoid lock-upgrade deadlocks.
LOCK TABLE public.stream_nodes IN ACCESS EXCLUSIVE MODE;
UPDATE public.stream_nodes
SET hw_accel_override = NULL,
    env_managed = array_remove(env_managed, 'hw_accel_override')
WHERE hw_accel_override = 'rkmpp';
ALTER TABLE public.stream_nodes DROP CONSTRAINT stream_nodes_hw_accel_override_check;
ALTER TABLE public.stream_nodes
    ADD CONSTRAINT stream_nodes_hw_accel_override_check
        CHECK (hw_accel_override IN ('auto', 'qsv', 'vaapi', 'nvenc', 'videotoolbox', 'none'));
