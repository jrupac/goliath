-- Add durable reading activity rollup tables.
--
-- older-binaries: compatible
--
-- Read articles are garbage-collected after a short retention window, so
-- long-term reading patterns (hour-of-day, day-of-week, streaks, and
-- per-feed engagement) are rolled up into compact bucket tables that outlive
-- both article GC and Prometheus TSDB retention.

SET DATABASE TO Goliath;

CREATE TABLE IF NOT EXISTS ReadingActivity
(
    userid      UUID     NOT NULL,
    bucket_date DATE     NOT NULL,
    hour        SMALLINT NOT NULL,
    scope       STRING   NOT NULL,
    count       INT      NOT NULL DEFAULT 0,
    PRIMARY KEY (userid, bucket_date, hour, scope),
    CONSTRAINT fk_reading_activity_user
        FOREIGN KEY (userid)
            REFERENCES UserTable (id)
            ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS FeedReadActivity
(
    userid      UUID   NOT NULL,
    bucket_date DATE   NOT NULL,
    feedid      INT    NOT NULL,
    scope       STRING NOT NULL,
    count       INT    NOT NULL DEFAULT 0,
    PRIMARY KEY (userid, bucket_date, feedid, scope),
    CONSTRAINT fk_feed_read_activity_user
        FOREIGN KEY (userid)
            REFERENCES UserTable (id)
            ON DELETE CASCADE,
    CONSTRAINT fk_feed_read_activity_feed
        FOREIGN KEY (userid, feedid)
            REFERENCES Feed (userid, id)
            ON DELETE CASCADE
);

GRANT ALL ON TABLE ReadingActivity TO goliath;
GRANT ALL ON TABLE FeedReadActivity TO goliath;
