-- Alerting: threshold rules evaluated by the API every 30 s (SPEC FR-6,
-- ADR-0005). A rule carries its own state, so the state machine resumes
-- where it was after an API restart; every transition is appended to
-- alert_events in the same transaction as the state change.

CREATE TABLE alert_rules (
    id                bigint           GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name              text             NOT NULL CHECK (length(name) BETWEEN 1 AND 128),
    -- The value of the Prometheus label service_name.
    service           text             NOT NULL CHECK (length(service) BETWEEN 1 AND 256),
    signal            text             NOT NULL CHECK (signal IN ('error_rate', 'latency_p95', 'request_rate')),
    comparator        text             NOT NULL CHECK (comparator IN ('>', '<')),
    -- An error rate is a 0-1 share, latency is in seconds and a request rate
    -- is per second. 'NaN' sorts above 'Infinity' in PostgreSQL, so the upper
    -- bound rejects it too.
    threshold         double precision NOT NULL CHECK (threshold >= 0 AND threshold < 'Infinity'),
    window_seconds    integer          NOT NULL CHECK (window_seconds BETWEEN 60 AND 3600),
    for_seconds       integer          NOT NULL CHECK (for_seconds BETWEEN 0 AND 3600),
    enabled           boolean          NOT NULL DEFAULT true,

    state             text             NOT NULL DEFAULT 'ok' CHECK (state IN ('ok', 'pending', 'firing')),
    -- When the condition started to hold: the start of pending, kept while
    -- firing, so the for duration is measured from it.
    active_since      timestamptz,
    -- Bumped by every edit. The evaluator saves a result only for the
    -- version it evaluated, so an edit made during an evaluation wins.
    version           integer          NOT NULL DEFAULT 1 CHECK (version >= 1),
    last_evaluated_at timestamptz,
    -- Why the last evaluation could not run (Prometheus down, for example);
    -- cleared by the next one that succeeds. The state is kept meanwhile.
    last_error        text,
    created_at        timestamptz      NOT NULL DEFAULT now(),
    updated_at        timestamptz      NOT NULL DEFAULT now(),
    CHECK (signal <> 'error_rate' OR threshold <= 1),
    CHECK ((state = 'ok') = (active_since IS NULL))
);

CREATE INDEX alert_rules_name_idx ON alert_rules (name, id);

-- Append-only history of every state transition. The rule's name and service
-- are copied in, so the history keeps saying what fired even after the rule
-- is renamed. Deleting a rule deletes its history (the API contract).
CREATE TABLE alert_events (
    id          bigint           GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    rule_id     bigint           NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
    rule_name   text             NOT NULL,
    service     text             NOT NULL,
    state       text             NOT NULL CHECK (state IN ('pending', 'firing', 'resolved')),
    -- Why: an evaluation, or an edit of the rule (which resets it to ok).
    cause       text             NOT NULL CHECK (cause IN ('evaluation', 'rule_changed')),
    -- The signal's value at the transition; NULL when there was none (no
    -- traffic, or a reset by an edit).
    value       double precision,
    -- The PromQL that produced the value, as evidence; empty for an edit.
    query       text             NOT NULL DEFAULT '',
    observed_at timestamptz      NOT NULL,
    CHECK (cause = 'evaluation' OR state = 'resolved')
);

CREATE INDEX alert_events_observed_at_idx ON alert_events (observed_at DESC, id DESC);
CREATE INDEX alert_events_rule_id_idx ON alert_events (rule_id, observed_at DESC, id DESC);
