-- Run once in the dedicated plugin schema (set it as search_path first).
CREATE TABLE plugin_state_v1 (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    payload jsonb NOT NULL CHECK (jsonb_typeof(payload) = 'object')
);
