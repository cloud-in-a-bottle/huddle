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
