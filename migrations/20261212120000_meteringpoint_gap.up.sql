-- platform#310: gap of a metering point at the same member (INACTIVE -> ACTIVE again); the report skips it instead of counting L0.
CREATE TABLE IF NOT EXISTS base.meteringpoint_gap
(
    tenant            TEXT      NOT NULL,
    metering_point_id TEXT      NOT NULL,
    participant_id    UUID      NOT NULL,
    gap_from          DATE      NOT NULL,
    gap_to            DATE      NOT NULL,
    created_at        TIMESTAMP NOT NULL DEFAULT now(),
    CONSTRAINT meteringpoint_gap_pk PRIMARY KEY (tenant, metering_point_id, participant_id, gap_from),
    CONSTRAINT meteringpoint_gap_range CHECK (gap_from <= gap_to),
    CONSTRAINT meteringpoint_gap_participant_fk FOREIGN KEY (participant_id) REFERENCES base.participant (id) ON DELETE CASCADE
);
