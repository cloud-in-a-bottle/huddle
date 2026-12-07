// Package store persists rooms and recordings in SQLite.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Room is a persistent meeting room with a secret join link.
type Room struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Secret     string    `json:"secret"`
	AutoRecord bool      `json:"auto_record"`
	CreatedAt  time.Time `json:"created_at"`
}

// Recording is one recording session of a room. Its track files and timing live in manifest.json in Dir.
type Recording struct {
	ID        string     `json:"id"`
	RoomID    string     `json:"room_id"`
	RoomName  string     `json:"room_name"`
	Dir       string     `json:"-"`
	StartedAt time.Time  `json:"started_at"`
	EndedAt   *time.Time `json:"ended_at"`
	Error     string     `json:"error,omitempty"`
	// ShareSecret, when set, lets anyone with /r/<secret> watch the recording.
	ShareSecret string `json:"share_secret,omitempty"`
}

// ChatMessage is one chat message sent in a room's call.
type ChatMessage struct {
	ID       string    `json:"id"`
	RoomID   string    `json:"-"`
	Identity string    `json:"identity"`
	Name     string    `json:"name"`
	Text     string    `json:"text"`
	SentAt   time.Time `json:"sent_at"`
}

// Store wraps the database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS rooms (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	secret TEXT NOT NULL UNIQUE,
	auto_record INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS recordings (
	id TEXT PRIMARY KEY,
	room_id TEXT NOT NULL,
	room_name TEXT NOT NULL,
	dir TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	ended_at INTEGER,
	error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS recordings_started ON recordings(started_at);
CREATE TABLE IF NOT EXISTS chat_messages (
	id TEXT PRIMARY KEY,
	room_id TEXT NOT NULL,
	identity TEXT NOT NULL,
	name TEXT NOT NULL,
	text TEXT NOT NULL,
	sent_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_room_time ON chat_messages(room_id, sent_at);
`

const recordingCols = `id, room_id, room_name, dir, started_at, ended_at, error, share_secret`

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("migrating: %w", err)
	}
	if err := addColumn(db, "recordings", "share_secret", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return nil, fmt.Errorf("migrating: %w", err)
	}
	return &Store{db: db}, nil
}

// addColumn adds a column to a table unless it is already there.
func addColumn(db *sql.DB, table, column, decl string) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, decl))
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// RandomToken returns n random bytes, base64url encoded without padding.
func RandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// CreateRoom creates a room with a fresh 128-bit join secret.
func (s *Store) CreateRoom(name string, autoRecord bool) (*Room, error) {
	r := &Room{
		ID:         "r_" + RandomToken(9),
		Name:       name,
		Secret:     RandomToken(16),
		AutoRecord: autoRecord,
		CreatedAt:  time.Now().UTC(),
	}
	_, err := s.db.Exec(`INSERT INTO rooms (id, name, secret, auto_record, created_at) VALUES (?, ?, ?, ?, ?)`,
		r.ID, r.Name, r.Secret, boolInt(r.AutoRecord), r.CreatedAt.UnixMilli())
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ListRooms returns all rooms, newest first.
func (s *Store) ListRooms() ([]*Room, error) {
	rows, err := s.db.Query(`SELECT id, name, secret, auto_record, created_at FROM rooms ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Room
	for rows.Next() {
		r, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRoom looks a room up by id.
func (s *Store) GetRoom(id string) (*Room, error) {
	return scanRoom(s.db.QueryRow(`SELECT id, name, secret, auto_record, created_at FROM rooms WHERE id = ?`, id))
}

// GetRoomBySecret looks a room up by its join secret.
func (s *Store) GetRoomBySecret(secret string) (*Room, error) {
	return scanRoom(s.db.QueryRow(`SELECT id, name, secret, auto_record, created_at FROM rooms WHERE secret = ?`, secret))
}

// UpdateRoom saves a room's name and auto-record flag.
func (s *Store) UpdateRoom(r *Room) error {
	return expectOne(s.db.Exec(`UPDATE rooms SET name = ?, auto_record = ? WHERE id = ?`, r.Name, boolInt(r.AutoRecord), r.ID))
}

// RotateSecret gives a room a new join secret, invalidating the old link.
func (s *Store) RotateSecret(id string) (*Room, error) {
	if err := expectOne(s.db.Exec(`UPDATE rooms SET secret = ? WHERE id = ?`, RandomToken(16), id)); err != nil {
		return nil, err
	}
	return s.GetRoom(id)
}

// DeleteRoom deletes a room. Its recordings are kept.
func (s *Store) DeleteRoom(id string) error {
	return expectOne(s.db.Exec(`DELETE FROM rooms WHERE id = ?`, id))
}

// CreateRecording records the start of a recording session.
func (s *Store) CreateRecording(rec *Recording) error {
	_, err := s.db.Exec(`INSERT INTO recordings (id, room_id, room_name, dir, started_at) VALUES (?, ?, ?, ?, ?)`,
		rec.ID, rec.RoomID, rec.RoomName, rec.Dir, rec.StartedAt.UnixMilli())
	return err
}

// FinishRecording marks a recording as ended.
func (s *Store) FinishRecording(id string, endedAt time.Time, errMsg string) error {
	_, err := s.db.Exec(`UPDATE recordings SET ended_at = ?, error = ? WHERE id = ?`, endedAt.UnixMilli(), errMsg, id)
	return err
}

// FinishInterruptedRecordings closes recordings left open by a crash or restart.
func (s *Store) FinishInterruptedRecordings() error {
	_, err := s.db.Exec(`UPDATE recordings SET ended_at = ?, error = 'interrupted by a restart' WHERE ended_at IS NULL`,
		time.Now().UnixMilli())
	return err
}

// ListRecordings returns all recordings, newest first.
func (s *Store) ListRecordings() ([]*Recording, error) {
	rows, err := s.db.Query(`SELECT ` + recordingCols + ` FROM recordings ORDER BY started_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Recording
	for rows.Next() {
		rec, err := scanRecording(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// GetRecording looks a recording up by id.
func (s *Store) GetRecording(id string) (*Recording, error) {
	return scanRecording(s.db.QueryRow(`SELECT `+recordingCols+` FROM recordings WHERE id = ?`, id))
}

// GetRecordingByShareSecret looks a shared recording up by its share secret.
func (s *Store) GetRecordingByShareSecret(secret string) (*Recording, error) {
	if secret == "" {
		return nil, ErrNotFound
	}
	return scanRecording(s.db.QueryRow(`SELECT `+recordingCols+` FROM recordings WHERE share_secret = ?`, secret))
}

// ShareRecording gives a recording a share secret, keeping the existing one if it already has one.
func (s *Store) ShareRecording(id string) (*Recording, error) {
	if err := expectOne(s.db.Exec(`UPDATE recordings SET share_secret = ? WHERE id = ? AND share_secret = ''`,
		RandomToken(16), id)); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return s.GetRecording(id)
}

// UnshareRecording revokes a recording's share link.
func (s *Store) UnshareRecording(id string) error {
	return expectOne(s.db.Exec(`UPDATE recordings SET share_secret = '' WHERE id = ?`, id))
}

// DeleteRecording deletes a recording's row. The caller removes its files.
func (s *Store) DeleteRecording(id string) error {
	return expectOne(s.db.Exec(`DELETE FROM recordings WHERE id = ?`, id))
}

type scanner interface{ Scan(dest ...any) error }

func scanRoom(row scanner) (*Room, error) {
	var r Room
	var auto int
	var created int64
	if err := row.Scan(&r.ID, &r.Name, &r.Secret, &auto, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	r.AutoRecord = auto != 0
	r.CreatedAt = time.UnixMilli(created).UTC()
	return &r, nil
}

func scanRecording(row scanner) (*Recording, error) {
	var rec Recording
	var started int64
	var ended sql.NullInt64
	if err := row.Scan(&rec.ID, &rec.RoomID, &rec.RoomName, &rec.Dir, &started, &ended, &rec.Error, &rec.ShareSecret); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	rec.StartedAt = time.UnixMilli(started).UTC()
	if ended.Valid {
		t := time.UnixMilli(ended.Int64).UTC()
		rec.EndedAt = &t
	}
	return &rec, nil
}

func expectOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// AddChat stores a chat message, filling in its id and time.
func (s *Store) AddChat(m *ChatMessage) error {
	m.ID = "msg_" + RandomToken(9)
	m.SentAt = time.Now().UTC()
	_, err := s.db.Exec(`INSERT INTO chat_messages (id, room_id, identity, name, text, sent_at) VALUES (?, ?, ?, ?, ?, ?)`,
		m.ID, m.RoomID, m.Identity, m.Name, m.Text, m.SentAt.UnixMilli())
	return err
}

// ListChat returns a room's messages sent in [from, to], oldest first. A zero to means no upper bound.
func (s *Store) ListChat(roomID string, from, to time.Time) ([]*ChatMessage, error) {
	upper := int64(1<<62 - 1)
	if !to.IsZero() {
		upper = to.UnixMilli()
	}
	rows, err := s.db.Query(`SELECT id, room_id, identity, name, text, sent_at FROM chat_messages
		WHERE room_id = ? AND sent_at >= ? AND sent_at <= ? ORDER BY sent_at, rowid`, roomID, from.UnixMilli(), upper)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatMessage{}
	for rows.Next() {
		var m ChatMessage
		var sent int64
		if err := rows.Scan(&m.ID, &m.RoomID, &m.Identity, &m.Name, &m.Text, &sent); err != nil {
			return nil, err
		}
		m.SentAt = time.UnixMilli(sent).UTC()
		out = append(out, &m)
	}
	return out, rows.Err()
}

// DeleteChat forgets a room's chat; called when its call ends.
func (s *Store) DeleteChat(roomID string) error {
	_, err := s.db.Exec(`DELETE FROM chat_messages WHERE room_id = ?`, roomID)
	return err
}

// PruneChat deletes messages older than before, as a backstop for calls whose end was never seen.
func (s *Store) PruneChat(before time.Time) error {
	_, err := s.db.Exec(`DELETE FROM chat_messages WHERE sent_at < ?`, before.UnixMilli())
	return err
}
