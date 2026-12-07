// Package recorder records every published track of a room to its own file, without transcoding.
//
// The recorder joins the room as a hidden participant over loopback, subscribes to every track at the highest
// simulcast layer, and writes each one's encoded frames straight into a WebM file. A manifest.json next to the files
// records who each track belongs to and when it started relative to the session, so the tracks can be aligned and
// composited later.
package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/pkg/samplebuilder"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"

	"github.com/cloud-in-a-bottle/huddle/internal/store"
)

// Identity is the participant identity the recorder joins with.
const Identity = "huddle-recorder"

const (
	// How long a recording keeps going after the last participant leaves, in case they rejoin.
	emptyGrace = 60 * time.Second
	// How long a recording started in an empty room waits for someone to join.
	neverJoinedGrace = 5 * time.Minute
	// How often the recorder asks video senders for a keyframe. Each keyframe becomes a seek point in the file;
	// WebRTC senders otherwise only send one on request, so a still scene could go minutes without any.
	keyframeInterval = 10 * time.Second
	// Sample builder reorder windows, in packets.
	maxVideoLate = 1000
	maxAudioLate = 200
)

// RoomMetadata is the room metadata clients read to show the recording indicator.
type RoomMetadata struct {
	Recording bool `json:"recording"`
}

// Manifest describes a recording session's files.
type Manifest struct {
	RecordingID string           `json:"recording_id"`
	RoomID      string           `json:"room_id"`
	RoomName    string           `json:"room_name"`
	StartedAt   time.Time        `json:"started_at"`
	EndedAt     *time.Time       `json:"ended_at,omitempty"`
	Tracks      []*ManifestTrack `json:"tracks"`
}

// ManifestTrack describes one track file.
type ManifestTrack struct {
	File                string `json:"file"`
	ParticipantIdentity string `json:"participant_identity"`
	ParticipantName     string `json:"participant_name"`
	TrackSID            string `json:"track_sid"`
	Kind                string `json:"kind"`
	Source              string `json:"source"`
	Codec               string `json:"codec"`
	// Width and Height are the largest resolution seen. The stream starts on a low simulcast layer and steps up,
	// and the WebM header records the first keyframe's size, so prefer these.
	Width     int        `json:"width,omitempty"`
	Height    int        `json:"height,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// StartOffsetMs is when the first frame arrived, relative to the session's StartedAt. Every timestamp in the
	// file is relative to that first frame, so adding this offset places the track on the session timeline.
	StartOffsetMs int64  `json:"start_offset_ms"`
	DurationMs    int64  `json:"duration_ms"`
	Error         string `json:"error,omitempty"`
}

// Manager owns the active recording sessions.
type Manager struct {
	lkURL      string
	keys       [2]string
	baseDir    string
	store      *store.Store
	roomClient *lksdk.RoomServiceClient

	mu     sync.Mutex
	active map[string]*session // keyed by room id (which is also the LiveKit room name)
}

// NewManager builds a recording manager.
func NewManager(lkURL, apiKey, apiSecret, baseDir string, st *store.Store) *Manager {
	httpURL := strings.Replace(lkURL, "ws://", "http://", 1)
	return &Manager{
		lkURL:      lkURL,
		keys:       [2]string{apiKey, apiSecret},
		baseDir:    baseDir,
		store:      st,
		roomClient: lksdk.NewRoomServiceClient(httpURL, apiKey, apiSecret),
		active:     map[string]*session{},
	}
}

// Active returns the id of the room's in-progress recording, or "".
func (m *Manager) Active(roomID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.active[roomID]; ok {
		return s.rec.ID
	}
	return ""
}

// Start starts recording a room. Starting a room that is already recording returns the existing recording.
func (m *Manager) Start(room *store.Room) (*store.Recording, error) {
	m.mu.Lock()
	if s, ok := m.active[room.ID]; ok {
		m.mu.Unlock()
		return s.rec, nil
	}
	now := time.Now().UTC()
	rec := &store.Recording{
		ID:        "rec_" + store.RandomToken(9),
		RoomID:    room.ID,
		RoomName:  room.Name,
		StartedAt: now,
	}
	rec.Dir = filepath.Join(m.baseDir, now.Format("2006-01-02_150405")+"_"+safeName(room.Name)+"_"+rec.ID)
	s := &session{
		mgr:     m,
		rec:     rec,
		tracks:  map[string]*trackRecorder{},
		stopped: make(chan struct{}),
		manifest: &Manifest{
			RecordingID: rec.ID, RoomID: room.ID, RoomName: room.Name, StartedAt: now, Tracks: []*ManifestTrack{},
		},
	}
	m.active[room.ID] = s
	m.mu.Unlock()

	if err := s.start(); err != nil {
		m.mu.Lock()
		delete(m.active, room.ID)
		m.mu.Unlock()
		return nil, err
	}
	return rec, nil
}

// Stop stops the room's recording, if any, and waits for its files to be finalized.
func (m *Manager) Stop(roomID string) {
	m.mu.Lock()
	s, ok := m.active[roomID]
	m.mu.Unlock()
	if ok {
		s.stop("")
	}
}

// StopAll stops every recording; used on shutdown.
func (m *Manager) StopAll() {
	m.mu.Lock()
	sessions := make([]*session, 0, len(m.active))
	for _, s := range m.active {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Add(1)
		go func() { defer wg.Done(); s.stop("") }()
	}
	wg.Wait()
}

func (m *Manager) setRecordingFlag(roomID string, recording bool) {
	md, _ := json.Marshal(RoomMetadata{Recording: recording})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := m.roomClient.UpdateRoomMetadata(ctx, &livekit.UpdateRoomMetadataRequest{Room: roomID, Metadata: string(md)}); err != nil {
		slog.Warn("setting room recording flag", "room", roomID, "err", err)
	}
}

type session struct {
	mgr *Manager
	rec *store.Recording

	mu       sync.Mutex
	room     *lksdk.Room
	manifest *Manifest
	tracks   map[string]*trackRecorder // by track SID
	seq      int
	wg       sync.WaitGroup
	timer    *time.Timer
	everHad  bool
	stopOnce sync.Once
	stopped  chan struct{}
}

func (s *session) start() error {
	if err := os.MkdirAll(s.rec.Dir, 0o750); err != nil {
		return err
	}
	if err := s.mgr.store.CreateRecording(s.rec); err != nil {
		return err
	}
	s.writeManifest()

	at := auth.NewAccessToken(s.mgr.keys[0], s.mgr.keys[1])
	grant := &auth.VideoGrant{RoomJoin: true, Room: s.rec.RoomID, Hidden: true, Recorder: true}
	grant.SetCanPublish(false)
	grant.SetCanPublishData(false)
	grant.SetCanSubscribe(true)
	at.SetVideoGrant(grant).SetIdentity(Identity).SetName("Recorder").SetValidFor(24 * time.Hour)
	token, err := at.ToJWT()
	if err != nil {
		return s.fail(err)
	}

	cb := lksdk.NewRoomCallback()
	cb.ParticipantCallback.OnTrackSubscribed = s.onTrackSubscribed
	cb.OnParticipantConnected = func(*lksdk.RemoteParticipant) { s.updateEmptyTimer() }
	cb.OnParticipantDisconnected = func(*lksdk.RemoteParticipant) { s.updateEmptyTimer() }
	cb.OnDisconnected = func() {
		go s.stop("disconnected from the room")
	}
	room, err := lksdk.ConnectToRoomWithToken(s.mgr.lkURL, token, cb, lksdk.WithAutoSubscribe(true))
	if err != nil {
		return s.fail(fmt.Errorf("joining room: %w", err))
	}
	s.mu.Lock()
	s.room = room
	s.mu.Unlock()
	s.updateEmptyTimer()
	s.mgr.setRecordingFlag(s.rec.RoomID, true)
	slog.Info("recording started", "room", s.rec.RoomID, "recording", s.rec.ID, "dir", s.rec.Dir)
	return nil
}

func (s *session) fail(err error) error {
	_ = s.mgr.store.FinishRecording(s.rec.ID, time.Now(), err.Error())
	return err
}

// updateEmptyTimer arms a stop timer while nobody but the recorder is in the room, and disarms it otherwise.
func (s *session) updateEmptyTimer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.room == nil {
		return
	}
	n := 0
	for _, p := range s.room.GetRemoteParticipants() {
		if p.Identity() != Identity {
			n++
		}
	}
	if n > 0 {
		s.everHad = true
		if s.timer != nil {
			s.timer.Stop()
			s.timer = nil
		}
		return
	}
	if s.timer != nil {
		return
	}
	grace := neverJoinedGrace
	if s.everHad {
		grace = emptyGrace
	}
	s.timer = time.AfterFunc(grace, func() { s.stop("") })
}

func (s *session) onTrackSubscribed(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	codec := track.Codec()
	mime := strings.ToLower(codec.MimeType)
	kind := "audio"
	if track.Kind() == webrtc.RTPCodecTypeVideo {
		kind = "video"
		if err := pub.SetVideoQuality(livekit.VideoQuality_HIGH); err != nil {
			slog.Warn("requesting high video layer", "err", err)
		}
	}

	s.mu.Lock()
	s.seq++
	source := strings.ToLower(pub.Source().String())
	file := fmt.Sprintf("%03d_%s_%s.webm", s.seq, safeName(rp.Identity()), source)
	mt := &ManifestTrack{
		File:                file,
		ParticipantIdentity: rp.Identity(),
		ParticipantName:     rp.Name(),
		TrackSID:            pub.SID(),
		Kind:                kind,
		Source:              source,
		Codec:               mime,
	}
	s.manifest.Tracks = append(s.manifest.Tracks, mt)
	w, err := newWebmWriter(filepath.Join(s.rec.Dir, file), mime, codec.Channels)
	if err != nil {
		mt.Error = err.Error()
		s.mu.Unlock()
		slog.Warn("not recording track", "track", pub.SID(), "err", err)
		s.writeManifest()
		return
	}
	tr := &trackRecorder{session: s, track: track, writer: w, meta: mt, pli: func() { rp.WritePLI(track.SSRC()) }}
	s.tracks[pub.SID()] = tr
	s.wg.Add(1)
	s.mu.Unlock()

	s.writeManifest()
	if kind == "video" {
		tr.pli()
	}
	go tr.run()
}

func (s *session) stop(errMsg string) {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		if s.timer != nil {
			s.timer.Stop()
		}
		room := s.room
		s.mu.Unlock()

		if room != nil {
			// Clear the indicator before leaving, while the room certainly still exists.
			s.mgr.setRecordingFlag(s.rec.RoomID, false)
			room.Disconnect()
		}
		// Disconnecting ends every track's ReadRTP with EOF, so the writers drain and close.
		s.wg.Wait()

		now := time.Now().UTC()
		s.mu.Lock()
		s.manifest.EndedAt = &now
		s.mu.Unlock()
		s.writeManifest()
		s.writeChat(now)
		if err := s.mgr.store.FinishRecording(s.rec.ID, now, errMsg); err != nil {
			slog.Error("finishing recording", "err", err)
		}
		s.mgr.mu.Lock()
		if s.mgr.active[s.rec.RoomID] == s {
			delete(s.mgr.active, s.rec.RoomID)
		}
		s.mgr.mu.Unlock()
		close(s.stopped)
		slog.Info("recording stopped", "room", s.rec.RoomID, "recording", s.rec.ID, "reason", errMsg)
	})
	<-s.stopped
}

// writeManifest atomically rewrites manifest.json so it is always valid, even mid-recording.
func (s *session) writeManifest() {
	s.mu.Lock()
	b, err := json.MarshalIndent(s.manifest, "", "  ")
	s.mu.Unlock()
	if err != nil {
		slog.Error("encoding manifest", "err", err)
		return
	}
	path := filepath.Join(s.rec.Dir, "manifest.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		slog.Error("writing manifest", "err", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		slog.Error("writing manifest", "err", err)
	}
}

// ChatEntry is one chat message in a recording's chat.json.
type ChatEntry struct {
	// OffsetMs is when the message was sent, relative to the recording's start (manifest.json started_at).
	OffsetMs            int64     `json:"offset_ms"`
	SentAt              time.Time `json:"sent_at"`
	ParticipantIdentity string    `json:"participant_identity"`
	ParticipantName     string    `json:"participant_name"`
	Text                string    `json:"text"`
}

// writeChat saves the chat sent while the recording ran to chat.json.
func (s *session) writeChat(end time.Time) {
	msgs, err := s.mgr.store.ListChat(s.rec.RoomID, s.rec.StartedAt, end)
	if err != nil {
		slog.Error("reading chat for recording", "err", err)
		return
	}
	entries := make([]ChatEntry, 0, len(msgs))
	for _, m := range msgs {
		entries = append(entries, ChatEntry{
			OffsetMs:            m.SentAt.Sub(s.rec.StartedAt).Milliseconds(),
			SentAt:              m.SentAt,
			ParticipantIdentity: m.Identity,
			ParticipantName:     m.Name,
			Text:                m.Text,
		})
	}
	b, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(s.rec.Dir, ChatFile), b, 0o640); err != nil {
		slog.Error("writing chat for recording", "err", err)
	}
}

// ChatFile is the name of a recording's chat log.
const ChatFile = "chat.json"

// ReadChat reads a recording's chat log; a recording without one has no chat.
func ReadChat(dir string) []ChatEntry {
	b, err := os.ReadFile(filepath.Join(dir, ChatFile))
	if err != nil {
		return []ChatEntry{}
	}
	var entries []ChatEntry
	if json.Unmarshal(b, &entries) != nil || entries == nil {
		return []ChatEntry{}
	}
	return entries
}

// ReadManifest reads a recording's manifest.
func ReadManifest(dir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type trackRecorder struct {
	session *session
	track   *webrtc.TrackRemote
	writer  *webmWriter
	meta    *ManifestTrack
	pli     func()
}

func (t *trackRecorder) run() {
	s := t.session
	defer s.wg.Done()

	codec := t.track.Codec()
	clockRate := codec.ClockRate
	var depacketizer rtp.Depacketizer
	maxLate := uint16(maxVideoLate)
	switch strings.ToLower(codec.MimeType) {
	case "video/vp8":
		depacketizer = &codecs.VP8Packet{}
	case "video/vp9":
		depacketizer = &codecs.VP9Packet{}
	default:
		depacketizer = &codecs.OpusPacket{}
		maxLate = maxAudioLate
	}
	var opts []samplebuilder.Option
	if t.meta.Kind == "video" {
		opts = append(opts, samplebuilder.WithPacketDroppedHandler(t.pli))
	}
	sb := samplebuilder.New(maxLate, depacketizer, clockRate, opts...)

	var (
		firstArrival time.Time
		haveTS       bool
		lastTS       uint32
		extTS        int64
		lastMs       int64
		lastPLI      time.Time
		writeErr     error
	)
	flush := func(force bool) {
		for {
			var sample, ts = sb.PopWithTimestamp()
			if force && sample == nil {
				sample, ts = sb.ForcePopWithTimestamp()
			}
			if sample == nil {
				return
			}
			if !haveTS {
				haveTS, lastTS = true, ts
			} else {
				extTS += int64(int32(ts - lastTS))
				lastTS = ts
			}
			ms := extTS * 1000 / int64(clockRate)
			err := t.writer.write(sample.Data, ms)
			switch {
			case errors.Is(err, errWaitingForKeyframe):
				if time.Since(lastPLI) > time.Second {
					lastPLI = time.Now()
					t.pli()
				}
			case err != nil:
				if writeErr == nil {
					writeErr = err
					slog.Error("writing track", "file", t.meta.File, "err", err)
				}
			default:
				lastMs = ms
				if t.meta.StartedAt == nil {
					s.mu.Lock()
					started := firstArrival
					t.meta.StartedAt = &started
					t.meta.StartOffsetMs = firstArrival.Sub(s.manifest.StartedAt).Milliseconds()
					t.meta.Width, t.meta.Height = t.writer.width, t.writer.height
					s.mu.Unlock()
					s.writeManifest()
				}
			}
		}
	}

	for {
		pkt, _, err := t.track.ReadRTP()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Warn("reading track", "file", t.meta.File, "err", err)
			}
			break
		}
		if firstArrival.IsZero() {
			// The arrival time of the first packet, before any buffering, is a common clock across all tracks.
			firstArrival = time.Now().UTC()
		}
		sb.Push(pkt)
		flush(false)
		if t.meta.Kind == "video" && t.writer.started() && time.Since(lastPLI) > keyframeInterval {
			lastPLI = time.Now()
			t.pli()
		}
	}
	flush(true)
	if err := t.writer.close(); err != nil && writeErr == nil {
		writeErr = err
	}

	now := time.Now().UTC()
	s.mu.Lock()
	t.meta.EndedAt = &now
	t.meta.DurationMs = lastMs
	t.meta.Width, t.meta.Height = t.writer.width, t.writer.height
	if writeErr != nil {
		t.meta.Error = writeErr.Error()
	} else if !t.writer.started() {
		t.meta.Error = "no media received"
	}
	s.mu.Unlock()
	s.writeManifest()
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func safeName(s string) string {
	s = strings.Trim(unsafeChars.ReplaceAllString(s, "-"), "-")
	if len(s) > 40 {
		s = s[:40]
	}
	if s == "" {
		s = "x"
	}
	return s
}
