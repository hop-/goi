package sqlite

// schema is the storage format of spec §5.2. Times are Unix milliseconds;
// headers are a protobuf-encoded goiv1.Headers. messages.size is the
// message's broker.Message.Size, kept so Counts can sum it without
// decoding headers.
const schema = `
CREATE TABLE topics (
	id           INTEGER PRIMARY KEY,
	name         TEXT    NOT NULL UNIQUE,
	created_at   INTEGER NOT NULL,
	next_offset  INTEGER NOT NULL,
	max_age_ms   INTEGER NOT NULL,
	max_messages INTEGER NOT NULL,
	ack_wait_ms  INTEGER NOT NULL,
	max_deliver  INTEGER NOT NULL
) STRICT;

CREATE TABLE messages (
	topic_id     INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
	"offset"     INTEGER NOT NULL,
	published_at INTEGER NOT NULL,
	headers      BLOB,
	payload      BLOB    NOT NULL,
	size         INTEGER NOT NULL,
	PRIMARY KEY (topic_id, "offset")
) STRICT, WITHOUT ROWID;

CREATE INDEX messages_published ON messages (topic_id, published_at);

CREATE TABLE groups (
	id          INTEGER PRIMARY KEY,
	topic_id    INTEGER NOT NULL REFERENCES topics(id) ON DELETE CASCADE,
	name        TEXT    NOT NULL,
	created_at  INTEGER NOT NULL,
	next_offset INTEGER NOT NULL,
	UNIQUE (topic_id, name)
) STRICT;

CREATE TABLE pending (
	group_id       INTEGER NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
	"offset"       INTEGER NOT NULL,
	delivery_count INTEGER NOT NULL,
	deadline       INTEGER NOT NULL,
	PRIMARY KEY (group_id, "offset")
) STRICT, WITHOUT ROWID;

CREATE INDEX pending_deadline ON pending (group_id, deadline);
`
