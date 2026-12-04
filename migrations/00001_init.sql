-- Initial schema: users, sessions, audit log, groups, group + direct messages.
-- +goose Up
CREATE TABLE users (
	id            INTEGER PRIMARY KEY,
	username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
	password_hash TEXT NOT NULL,
	status        TEXT NOT NULL DEFAULT 'pending',
	is_admin      INTEGER NOT NULL DEFAULT 0,
	created_at    INTEGER NOT NULL,
	approved_at   INTEGER,
	approved_by   INTEGER REFERENCES users(id),
	last_seen     INTEGER
);
CREATE TABLE sessions (
	token_hash TEXT PRIMARY KEY,
	user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	ip         TEXT
);
CREATE INDEX idx_sessions_user ON sessions(user_id);
CREATE TABLE user_events (
	id         INTEGER PRIMARY KEY,
	user_id    INTEGER REFERENCES users(id) ON DELETE SET NULL,
	username   TEXT NOT NULL,
	event      TEXT NOT NULL,
	detail     TEXT,
	ip         TEXT,
	created_at INTEGER NOT NULL
);
CREATE INDEX idx_events_time ON user_events(created_at);
CREATE INDEX idx_events_user ON user_events(user_id, created_at);
CREATE TABLE chat_groups (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE COLLATE NOCASE,
	created_by INTEGER NOT NULL REFERENCES users(id),
	created_at INTEGER NOT NULL
);
CREATE TABLE group_members (
	group_id  INTEGER NOT NULL REFERENCES chat_groups(id) ON DELETE CASCADE,
	user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	role      TEXT NOT NULL DEFAULT 'member',
	joined_at INTEGER NOT NULL,
	PRIMARY KEY (group_id, user_id)
);
CREATE INDEX idx_members_user ON group_members(user_id);
CREATE TABLE group_messages (
	id         INTEGER PRIMARY KEY,
	msg_id     TEXT NOT NULL,
	group_id   INTEGER NOT NULL REFERENCES chat_groups(id) ON DELETE CASCADE,
	sender_id  INTEGER NOT NULL REFERENCES users(id),
	type       TEXT NOT NULL,
	body       BLOB NOT NULL,
	file_name  TEXT,
	file_size  INTEGER,
	file_token TEXT,
	created_at INTEGER NOT NULL
);
CREATE INDEX idx_gmsg ON group_messages(group_id, id);
CREATE TABLE direct_messages (
	id           INTEGER PRIMARY KEY,
	msg_id       TEXT NOT NULL,
	user_lo      INTEGER NOT NULL REFERENCES users(id),  -- min(sender, recipient)
	user_hi      INTEGER NOT NULL REFERENCES users(id),  -- max(sender, recipient)
	sender_id    INTEGER NOT NULL REFERENCES users(id),
	type         TEXT NOT NULL,
	body         BLOB NOT NULL,                          -- compressed, see compress.go
	file_name    TEXT,
	file_size    INTEGER,
	file_token   TEXT,
	created_at   INTEGER NOT NULL
);
CREATE INDEX idx_dm_pair ON direct_messages(user_lo, user_hi, id);

-- +goose Down
DROP TABLE direct_messages;
DROP TABLE group_messages;
DROP TABLE group_members;
DROP TABLE chat_groups;
DROP TABLE user_events;
DROP TABLE sessions;
DROP TABLE users;
