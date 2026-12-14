package worker

import (
	"fmt"
	"strings"

	"gorm.io/gorm"
)

const schemaTablesSQL = `
CREATE TABLE IF NOT EXISTS profiles (
	email TEXT PRIMARY KEY,
	last_seen TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS authors (
	id TEXT PRIMARY KEY,
	name TEXT
);
CREATE TABLE IF NOT EXISTS channels (
	id TEXT,
	name TEXT,
	team_name TEXT,
	type TEXT,
	last_sync TIMESTAMP,
	profile_email TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (profile_email, id)
);
CREATE TABLE IF NOT EXISTS message_reactions (
	message_id INTEGER,
	key TEXT,
	emoji TEXT,
	count INTEGER,
	profile_email TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (profile_email, message_id, key)
);
CREATE TABLE IF NOT EXISTS message_mentions (
	message_id INTEGER,
	author_id TEXT,
	profile_email TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (profile_email, message_id, author_id)
);
CREATE TABLE IF NOT EXISTS message_attachments (
	message_id INTEGER,
	filename TEXT,
	checksum TEXT,
	extension TEXT,
	size INTEGER,
	profile_email TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (profile_email, message_id, checksum)
);
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER,
	thread_id INTEGER,
	channel_id TEXT,
	direction TEXT,
	author_id TEXT,
	content TEXT,
	reactions TEXT,
	timestamp TIMESTAMP,
	recorded_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	profile_email TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (profile_email, id)
);
`

const schemaIndexesSQL = `
CREATE INDEX IF NOT EXISTS idx_messages_channel_timestamp ON messages(channel_id, timestamp);
CREATE INDEX IF NOT EXISTS idx_messages_thread_id ON messages(thread_id);
CREATE INDEX IF NOT EXISTS idx_messages_author_id ON messages(author_id);
CREATE INDEX IF NOT EXISTS idx_messages_timestamp ON messages(timestamp);
CREATE INDEX IF NOT EXISTS idx_message_mentions_author_id ON message_mentions(author_id);
CREATE INDEX IF NOT EXISTS idx_message_attachments_checksum ON message_attachments(checksum);
CREATE INDEX IF NOT EXISTS idx_authors_name ON authors(name);
CREATE INDEX IF NOT EXISTS idx_channels_name ON channels(name);
CREATE INDEX IF NOT EXISTS idx_messages_channel_id ON messages(channel_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_messages_profile_channel ON messages(profile_email, channel_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_channels_profile ON channels(profile_email, id);
CREATE INDEX IF NOT EXISTS idx_message_reactions_profile ON message_reactions(profile_email, message_id);
CREATE INDEX IF NOT EXISTS idx_message_mentions_profile ON message_mentions(profile_email, message_id);
CREATE INDEX IF NOT EXISTS idx_message_attachments_profile ON message_attachments(profile_email, message_id);
`

var legacyColumnStatements = []string{
	"ALTER TABLE channels ADD COLUMN last_sync TIMESTAMP",
	"ALTER TABLE channels ADD COLUMN team_name TEXT",
	"ALTER TABLE message_attachments ADD COLUMN size INTEGER",
	"ALTER TABLE channels ADD COLUMN profile_email TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE messages ADD COLUMN profile_email TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE message_reactions ADD COLUMN profile_email TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE message_mentions ADD COLUMN profile_email TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE message_attachments ADD COLUMN profile_email TEXT NOT NULL DEFAULT ''",
}

func initializeSchema(db *gorm.DB) error {
	if err := db.Exec("PRAGMA busy_timeout = 5000").Error; err != nil {
		return fmt.Errorf("set busy timeout: %w", err)
	}

	_ = db.Exec("PRAGMA journal_mode = WAL").Error
	_ = db.Exec("PRAGMA synchronous = NORMAL").Error

	if err := db.Exec(schemaTablesSQL).Error; err != nil {
		return fmt.Errorf("initialize schema: %w", err)
	}

	for _, stmt := range legacyColumnStatements {
		_ = db.Exec(stmt).Error
	}

	if schemaNeedsRebuild(db) {
		if err := rebuildCompositeSchema(db); err != nil {
			return fmt.Errorf("migrate profile schema: %w", err)
		}
	}

	if err := db.Exec(schemaIndexesSQL).Error; err != nil {
		return fmt.Errorf("initialize indexes: %w", err)
	}

	return nil
}

func schemaNeedsRebuild(db *gorm.DB) bool {
	return !tableHasProfilePK(db, "channels") || !tableHasProfilePK(db, "messages")
}

func tableHasProfilePK(db *gorm.DB, table string) bool {
	var cols []struct {
		Name string `gorm:"column:name"`
		PK   int    `gorm:"column:pk"`
	}

	if err := db.Raw("PRAGMA table_info('" + table + "')").Scan(&cols).Error; err != nil {
		return false
	}

	hasProfile, hasID := false, false

	for _, c := range cols {
		if c.PK > 0 && c.Name == "profile_email" {
			hasProfile = true
		}

		if c.PK > 0 && c.Name == "id" {
			hasID = true
		}
	}

	return hasProfile && hasID
}

func rebuildCompositeSchema(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		_ = tx.Exec("PRAGMA foreign_keys = OFF").Error

		tables := []string{"authors", "channels", "messages", "message_reactions", "message_mentions", "message_attachments"}

		for _, table := range tables {
			_ = tx.Exec("DROP TABLE IF EXISTS legacy_" + table).Error

			if err := tx.Exec("ALTER TABLE " + table + " RENAME TO legacy_" + table).Error; err != nil {
				return err
			}
		}

		if err := tx.Exec(schemaTablesSQL).Error; err != nil {
			return err
		}

		if err := copyLegacyTables(tx); err != nil {
			return err
		}

		for _, table := range tables {
			if err := tx.Exec("DROP TABLE legacy_" + table).Error; err != nil {
				return err
			}
		}

		if err := repairProfileRows(tx); err != nil {
			return err
		}

		return nil
	})
}

func copyLegacyTables(tx *gorm.DB) error {
	statements := []string{
		`INSERT OR IGNORE INTO authors (id, name)
		 SELECT id, name FROM legacy_authors WHERE id != ''`,
		`INSERT OR IGNORE INTO channels (id, name, team_name, type, last_sync, profile_email)
		 SELECT id, name, team_name, type, last_sync, COALESCE(profile_email, '')
		 FROM legacy_channels WHERE id != ''`,
		`INSERT OR IGNORE INTO messages (id, thread_id, channel_id, direction, author_id, content, reactions, timestamp, recorded_at, profile_email)
		 SELECT id, thread_id, channel_id, direction, author_id, content, reactions, timestamp, recorded_at, COALESCE(profile_email, '')
		 FROM legacy_messages`,
		`INSERT OR IGNORE INTO message_reactions (message_id, key, emoji, count, profile_email)
		 SELECT message_id, key, emoji, count, COALESCE(profile_email, '')
		 FROM legacy_message_reactions`,
		`INSERT OR IGNORE INTO message_mentions (message_id, author_id, profile_email)
		 SELECT message_id, author_id, COALESCE(profile_email, '')
		 FROM legacy_message_mentions`,
		`INSERT OR IGNORE INTO message_attachments (message_id, filename, checksum, extension, size, profile_email)
		 SELECT message_id, filename, checksum, extension, size, COALESCE(profile_email, '')
		 FROM legacy_message_attachments`,
	}

	for _, stmt := range statements {
		if err := tx.Exec(stmt).Error; err != nil {
			return err
		}
	}

	return nil
}

// repairProfileRows fixes rows that predate profile-aware storage: profiles
// without a channel row get a copy of the channel, and self-chat messages that
// were captured through another profile are attributed to their real author.
func repairProfileRows(tx *gorm.DB) error {
	type selfChatRow struct {
		ID       int64  `gorm:"column:id"`
		AuthorID string `gorm:"column:author_id"`
	}

	var rows []selfChatRow

	err := tx.Raw(`
		SELECT id, COALESCE(author_id, '') AS author_id
		FROM messages
		WHERE channel_id = '48:notes' AND COALESCE(direction, '') != 'sent' AND COALESCE(author_id, '') != ''
	`).Scan(&rows).Error
	if err != nil {
		return err
	}

	for _, row := range rows {
		var profile string

		err := tx.Raw(`
			SELECT COALESCE(profile_email, '')
			FROM messages
			WHERE author_id = ? AND channel_id != '48:notes' AND COALESCE(profile_email, '') != ''
			GROUP BY profile_email
			ORDER BY COUNT(*) DESC, profile_email ASC
			LIMIT 1
		`, row.AuthorID).Scan(&profile).Error
		if err != nil || strings.TrimSpace(profile) == "" {
			continue
		}

		if err := tx.Exec(`
			UPDATE messages SET profile_email = ?, direction = 'sent'
			WHERE id = ? AND channel_id = '48:notes' AND COALESCE(direction, '') != 'sent'
		`, profile, row.ID).Error; err != nil {
			return err
		}
	}

	err = tx.Exec(`
		INSERT OR IGNORE INTO channels (id, name, team_name, type, last_sync, profile_email)
		SELECT c.id, c.name, c.team_name, c.type, NULL, m.profile_email
		FROM channels c
		JOIN (SELECT DISTINCT channel_id, profile_email FROM messages WHERE COALESCE(profile_email, '') != '') m
			ON m.channel_id = c.id AND m.profile_email != c.profile_email
		WHERE NOT EXISTS (
			SELECT 1 FROM channels x WHERE x.id = c.id AND x.profile_email = m.profile_email
		)
	`).Error
	if err != nil {
		return err
	}

	return tx.Exec(`
		INSERT OR IGNORE INTO profiles (email, last_seen)
		SELECT DISTINCT profile_email, CURRENT_TIMESTAMP
		FROM messages WHERE COALESCE(profile_email, '') != ''
	`).Error
}
