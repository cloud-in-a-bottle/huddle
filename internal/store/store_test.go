package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestRooms(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	r, err := s.CreateRoom("Standup", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Secret) < 22 {
		t.Fatalf("secret too short: %q", r.Secret)
	}
	got, err := s.GetRoomBySecret(r.Secret)
	if err != nil || got.ID != r.ID || !got.AutoRecord {
		t.Fatalf("lookup by secret: %+v %v", got, err)
	}
	rotated, err := s.RotateSecret(r.ID)
	if err != nil || rotated.Secret == r.Secret {
		t.Fatalf("rotate: %+v %v", rotated, err)
	}
	if _, err := s.GetRoomBySecret(r.Secret); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old secret still valid: %v", err)
	}
	if err := s.DeleteRoom(r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRoom(r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: %v", err)
	}
}

func TestInterruptedRecordings(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rec := &Recording{ID: "rec_1", RoomID: "r_1", RoomName: "x", Dir: "/tmp/x", StartedAt: time.Now()}
	if err := s.CreateRecording(rec); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishInterruptedRecordings(); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRecording("rec_1")
	if err != nil || got.EndedAt == nil || got.Error == "" {
		t.Fatalf("not finished: %+v %v", got, err)
	}
}

func TestShareRecording(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := &Recording{ID: "rec_1", RoomID: "r_1", RoomName: "x", Dir: "/tmp/x", StartedAt: time.Now()}
	if err := s.CreateRecording(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRecordingByShareSecret(""); !errors.Is(err, ErrNotFound) {
		t.Fatal("empty secret must not match unshared recordings")
	}
	shared, err := s.ShareRecording("rec_1")
	if err != nil || len(shared.ShareSecret) < 22 {
		t.Fatalf("share: %+v %v", shared, err)
	}
	again, _ := s.ShareRecording("rec_1")
	if again.ShareSecret != shared.ShareSecret {
		t.Fatal("sharing twice should keep the same link")
	}
	if got, err := s.GetRecordingByShareSecret(shared.ShareSecret); err != nil || got.ID != "rec_1" {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	if err := s.UnshareRecording("rec_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetRecordingByShareSecret(shared.ShareSecret); !errors.Is(err, ErrNotFound) {
		t.Fatal("revoked link still works")
	}
	// Reopening an existing database is a no-op migration.
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func TestChat(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now().Add(-time.Second)
	for _, text := range []string{"one", "two"} {
		if err := s.AddChat(&ChatMessage{RoomID: "r_1", Identity: "g", Name: "Ada", Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddChat(&ChatMessage{RoomID: "r_2", Identity: "g", Name: "Bob", Text: "elsewhere"}); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.ListChat("r_1", start, time.Time{})
	if err != nil || len(msgs) != 2 || msgs[0].Text != "one" || msgs[1].Text != "two" {
		t.Fatalf("list: %+v %v", msgs, err)
	}
	if msgs, _ := s.ListChat("r_1", time.Now().Add(time.Hour), time.Time{}); len(msgs) != 0 {
		t.Fatal("time window not applied")
	}
	if err := s.DeleteChat("r_1"); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := s.ListChat("r_1", start, time.Time{}); len(msgs) != 0 {
		t.Fatal("chat not deleted")
	}
	if err := s.PruneChat(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if msgs, _ := s.ListChat("r_2", start, time.Time{}); len(msgs) != 0 {
		t.Fatal("chat not pruned")
	}
}
