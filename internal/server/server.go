// Package server is the app's HTTP front: the owner dashboard and API, the public join page and token endpoint,
// and a reverse proxy that carries LiveKit signaling to the loopback livekit-server.
package server

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/webhook"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/cloud-in-a-bottle/huddle/internal/recorder"
	"github.com/cloud-in-a-bottle/huddle/internal/store"
	"github.com/cloud-in-a-bottle/huddle/web"
)

// Server holds the HTTP handlers' dependencies.
type Server struct {
	store         *store.Store
	recorder      *recorder.Manager
	roomClient    *lksdk.RoomServiceClient
	apiKey        string
	apiSecret     string
	recordingsDir string
	lkHealthy     func() bool
	static        fs.FS
	lkProxy       *httputil.ReverseProxy
	chatLimiter   rateLimiter
}

// Options configures a Server.
type Options struct {
	Store          *store.Store
	Recorder       *recorder.Manager
	LiveKitHTTPURL string
	APIKey         string
	APISecret      string
	RecordingsDir  string
	LiveKitHealthy func() bool
}

// New builds a Server.
func New(o Options) (*Server, error) {
	target, err := url.Parse(o.LiveKitHTTPURL)
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(web.Static, "static")
	if err != nil {
		return nil, err
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	return &Server{
		store:         o.Store,
		recorder:      o.Recorder,
		roomClient:    lksdk.NewRoomServiceClient(o.LiveKitHTTPURL, o.APIKey, o.APISecret),
		apiKey:        o.APIKey,
		apiSecret:     o.APISecret,
		recordingsDir: o.RecordingsDir,
		lkHealthy:     o.LiveKitHealthy,
		static:        static,
		lkProxy:       proxy,
	}, nil
}

// Handler returns the app's HTTP handler.
//
// Public routes (listed in the manifest's public_paths): /j/, /api/guest/, /rtc, /static/, and the recording share
// routes /r/ and /api/shared/.
// Everything else is owner-only: the router already refuses anonymous requests to it, and each owner handler
// also checks the router's owner header as a second line of defense.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /health", s.health)
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler(s.static)))
	mux.HandleFunc("GET /j/{secret}", s.page("join.html"))
	mux.HandleFunc("POST /api/guest/join", s.guestJoin)
	mux.HandleFunc("GET /api/guest/chat", s.chatHistory)
	mux.HandleFunc("POST /api/guest/chat", s.chatSend)
	mux.HandleFunc("GET /r/{secret}", s.page("viewer.html"))
	mux.HandleFunc("GET /api/shared/{secret}", s.sharedView)
	mux.HandleFunc("GET /r/{secret}/files/{file}", s.sharedFile)
	mux.Handle("/rtc", s.lkProxy)
	mux.Handle("/rtc/", s.lkProxy)

	// LiveKit calls this over loopback; requests are verified by their signature.
	mux.HandleFunc("POST /internal/livekit-webhook", s.webhook)

	mux.HandleFunc("GET /{$}", s.owner(s.page("admin.html")))
	mux.HandleFunc("GET /api/rooms", s.owner(s.listRooms))
	mux.HandleFunc("POST /api/rooms", s.owner(s.createRoom))
	mux.HandleFunc("PATCH /api/rooms/{id}", s.owner(s.updateRoom))
	mux.HandleFunc("DELETE /api/rooms/{id}", s.owner(s.deleteRoom))
	mux.HandleFunc("POST /api/rooms/{id}/rotate-link", s.owner(s.rotateLink))
	mux.HandleFunc("POST /api/rooms/{id}/recording", s.owner(s.setRecording))
	mux.HandleFunc("GET /api/recordings", s.owner(s.listRecordings))
	mux.HandleFunc("DELETE /api/recordings/{id}", s.owner(s.deleteRecording))
	mux.HandleFunc("GET /recordings", s.owner(s.page("recordings.html")))
	mux.HandleFunc("GET /recordings/{id}", s.owner(s.page("viewer.html")))
	mux.HandleFunc("GET /api/recordings/{id}/view", s.owner(s.ownerView))
	mux.HandleFunc("POST /api/recordings/{id}/share", s.owner(s.shareRecording))
	mux.HandleFunc("DELETE /api/recordings/{id}/share", s.owner(s.unshareRecording))
	mux.HandleFunc("GET /recordings/{id}/files/{file}", s.owner(s.recordingFile))
	mux.HandleFunc("GET /recordings/{id}/archive.zip", s.owner(s.recordingZip))

	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Join links carry their secret in the path; never leak it in a Referer.
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Permissions-Policy", "camera=(self), microphone=(self), display-capture=(self)")
		h.Set("Content-Security-Policy",
			"default-src 'self'; connect-src 'self' ws: wss:; img-src 'self' data: blob:; media-src 'self' blob:; "+
				"style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'")
		next.ServeHTTP(w, r)
	})
}

func staticHandler(fsys fs.FS) http.Handler {
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

func isOwner(r *http.Request) bool {
	return r.Header.Get("X-OpenHost-Is-Owner") == "true"
}

func (s *Server) owner(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isOwner(r) {
			http.Error(w, "owner login required", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

func (s *Server) page(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(s.static, name)
		if err != nil {
			http.Error(w, "missing page", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b)
	}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if !s.lkHealthy() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "starting", "livekit": "down"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- guests ---

type joinRequest struct {
	Secret string `json:"secret"`
	Name   string `json:"name"`
}

type joinResponse struct {
	Token      string `json:"token"`
	ChatToken  string `json:"chat_token,omitempty"`
	RoomID     string `json:"room_id"`
	RoomName   string `json:"room_name"`
	Identity   string `json:"identity"`
	IsHost     bool   `json:"is_host"`
	Recording  bool   `json:"recording"`
	AutoRecord bool   `json:"auto_record"`
}

// guestJoin returns a room preview for a valid link, or a LiveKit token when given a display name.
func (s *Server) guestJoin(w http.ResponseWriter, r *http.Request) {
	var req joinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid request")
		return
	}
	room, err := s.store.GetRoomBySecret(req.Secret)
	if errors.Is(err, store.ErrNotFound) || req.Secret == "" {
		httpError(w, http.StatusNotFound, "this link is not valid; ask the host for a new one")
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	resp := joinResponse{
		RoomID:     room.ID,
		RoomName:   room.Name,
		IsHost:     isOwner(r),
		Recording:  s.recorder.Active(room.ID) != "",
		AutoRecord: room.AutoRecord,
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		// A preview: room details only, no token.
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if utf8.RuneCountInString(name) > 60 {
		httpError(w, http.StatusBadRequest, "name is too long")
		return
	}
	prefix := "guest-"
	if resp.IsHost {
		prefix = "host-"
	}
	resp.Identity = prefix + store.RandomToken(6)
	grant := &auth.VideoGrant{RoomJoin: true, Room: room.ID, RoomAdmin: resp.IsHost}
	grant.SetCanPublish(true)
	grant.SetCanSubscribe(true)
	grant.SetCanPublishData(true)
	md, _ := json.Marshal(map[string]bool{"host": resp.IsHost})
	at := auth.NewAccessToken(s.apiKey, s.apiSecret).
		SetVideoGrant(grant).
		SetIdentity(resp.Identity).
		SetName(name).
		SetMetadata(string(md)).
		SetValidFor(2 * time.Hour)
	resp.Token, err = at.ToJWT()
	if err != nil {
		serverError(w, err)
		return
	}
	resp.ChatToken, err = s.chatToken(room.ID, resp.Identity, name)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) webhook(w http.ResponseWriter, r *http.Request) {
	ev, err := webhook.ReceiveWebhookEvent(r, auth.NewSimpleKeyProvider(s.apiKey, s.apiSecret))
	if err != nil {
		httpError(w, http.StatusUnauthorized, "invalid webhook")
		return
	}
	w.WriteHeader(http.StatusOK)
	roomID := ev.GetRoom().GetName()
	switch ev.GetEvent() {
	case webhook.EventParticipantJoined:
		if ev.GetParticipant().GetIdentity() == recorder.Identity {
			return
		}
		room, err := s.store.GetRoom(roomID)
		if err != nil || !room.AutoRecord || s.recorder.Active(room.ID) != "" {
			return
		}
		go func() {
			if _, err := s.recorder.Start(room); err != nil {
				slog.Error("auto-record failed", "room", room.ID, "err", err)
			}
		}()
	case webhook.EventRoomFinished:
		go func() {
			// The recorder copies the chat into the recording when it stops, so stop it first.
			s.recorder.Stop(roomID)
			if err := s.store.DeleteChat(roomID); err != nil {
				slog.Error("clearing chat", "room", roomID, "err", err)
			}
		}()
	}
}

// --- owner: rooms ---

type roomView struct {
	*store.Room
	Participants int    `json:"participants"`
	RecordingID  string `json:"recording_id"`
}

func (s *Server) listRooms(w http.ResponseWriter, r *http.Request) {
	rooms, err := s.store.ListRooms()
	if err != nil {
		serverError(w, err)
		return
	}
	live := map[string]int{}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if lr, err := s.roomClient.ListRooms(ctx, &livekit.ListRoomsRequest{}); err == nil {
		for _, lkRoom := range lr.Rooms {
			live[lkRoom.Name] = int(lkRoom.NumParticipants)
		}
	}
	out := make([]roomView, 0, len(rooms))
	for _, room := range rooms {
		v := roomView{Room: room, Participants: live[room.ID], RecordingID: s.recorder.Active(room.ID)}
		if v.RecordingID != "" && v.Participants > 0 {
			v.Participants-- // the recorder itself
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

type roomRequest struct {
	Name       *string `json:"name"`
	AutoRecord *bool   `json:"auto_record"`
}

func (req *roomRequest) validName() (string, bool) {
	if req.Name == nil {
		return "", false
	}
	name := strings.TrimSpace(*req.Name)
	return name, name != "" && utf8.RuneCountInString(name) <= 80
}

func (s *Server) createRoom(w http.ResponseWriter, r *http.Request) {
	var req roomRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid request")
		return
	}
	name, ok := req.validName()
	if !ok {
		httpError(w, http.StatusBadRequest, "a room needs a name of at most 80 characters")
		return
	}
	room, err := s.store.CreateRoom(name, req.AutoRecord != nil && *req.AutoRecord)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, room)
}

func (s *Server) updateRoom(w http.ResponseWriter, r *http.Request) {
	room, ok := s.loadRoom(w, r)
	if !ok {
		return
	}
	var req roomRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if req.Name != nil {
		name, ok := req.validName()
		if !ok {
			httpError(w, http.StatusBadRequest, "a room needs a name of at most 80 characters")
			return
		}
		room.Name = name
	}
	if req.AutoRecord != nil {
		room.AutoRecord = *req.AutoRecord
	}
	if err := s.store.UpdateRoom(room); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) deleteRoom(w http.ResponseWriter, r *http.Request) {
	room, ok := s.loadRoom(w, r)
	if !ok {
		return
	}
	s.recorder.Stop(room.ID)
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	// End the call for anyone still in it; an error just means the room was not active.
	_, _ = s.roomClient.DeleteRoom(ctx, &livekit.DeleteRoomRequest{Room: room.ID})
	if err := s.store.DeleteChat(room.ID); err != nil {
		slog.Error("clearing chat", "room", room.ID, "err", err)
	}
	if err := s.store.DeleteRoom(room.ID); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) rotateLink(w http.ResponseWriter, r *http.Request) {
	room, ok := s.loadRoom(w, r)
	if !ok {
		return
	}
	room, err := s.store.RotateSecret(room.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *Server) setRecording(w http.ResponseWriter, r *http.Request) {
	room, ok := s.loadRoom(w, r)
	if !ok {
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if !req.On {
		s.recorder.Stop(room.ID)
		writeJSON(w, http.StatusOK, map[string]any{"recording_id": ""})
		return
	}
	rec, err := s.recorder.Start(room)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recording_id": rec.ID})
}

func (s *Server) loadRoom(w http.ResponseWriter, r *http.Request) (*store.Room, bool) {
	room, err := s.store.GetRoom(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpError(w, http.StatusNotFound, "no such room")
		return nil, false
	}
	if err != nil {
		serverError(w, err)
		return nil, false
	}
	return room, true
}

// --- owner: recordings ---

type recordingView struct {
	*store.Recording
	Active   bool               `json:"active"`
	Manifest *recorder.Manifest `json:"manifest,omitempty"`
	Sizes    map[string]int64   `json:"sizes"`
}

func (s *Server) listRecordings(w http.ResponseWriter, r *http.Request) {
	recs, err := s.store.ListRecordings()
	if err != nil {
		serverError(w, err)
		return
	}
	out := make([]recordingView, 0, len(recs))
	for _, rec := range recs {
		v := recordingView{Recording: rec, Active: s.recorder.Active(rec.RoomID) == rec.ID, Sizes: map[string]int64{}}
		if m, err := recorder.ReadManifest(rec.Dir); err == nil {
			v.Manifest = m
			for _, t := range m.Tracks {
				if st, err := os.Stat(filepath.Join(rec.Dir, t.File)); err == nil {
					v.Sizes[t.File] = st.Size()
				}
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) loadRecording(w http.ResponseWriter, r *http.Request) (*store.Recording, bool) {
	rec, err := s.store.GetRecording(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpError(w, http.StatusNotFound, "no such recording")
		return nil, false
	}
	if err != nil {
		serverError(w, err)
		return nil, false
	}
	return rec, true
}

// recordingFiles lists the files that belong to a recording: its manifest plus every track file that exists.
func recordingFiles(rec *store.Recording) []string {
	files := []string{"manifest.json"}
	if _, err := os.Stat(filepath.Join(rec.Dir, recorder.ChatFile)); err == nil {
		files = append(files, recorder.ChatFile)
	}
	if m, err := recorder.ReadManifest(rec.Dir); err == nil {
		for _, t := range m.Tracks {
			if _, err := os.Stat(filepath.Join(rec.Dir, t.File)); err == nil {
				files = append(files, t.File)
			}
		}
	}
	return files
}

func (s *Server) recordingFile(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	name := r.PathValue("file")
	for _, f := range recordingFiles(rec) {
		if f == name {
			w.Header().Set("Content-Disposition", `attachment; filename="`+f+`"`)
			http.ServeFile(w, r, filepath.Join(rec.Dir, f))
			return
		}
	}
	httpError(w, http.StatusNotFound, "no such file")
}

func (s *Server) recordingZip(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filepath.Base(rec.Dir)+`.zip"`)
	zw := zip.NewWriter(w)
	for _, f := range recordingFiles(rec) {
		src, err := os.Open(filepath.Join(rec.Dir, f))
		if err != nil {
			continue
		}
		// Media is already compressed; store it as is.
		dst, err := zw.CreateHeader(&zip.FileHeader{Name: f, Method: zip.Store, Modified: time.Now()})
		if err == nil {
			_, err = io.Copy(dst, src)
		}
		_ = src.Close()
		if err != nil {
			slog.Warn("streaming recording zip", "err", err)
			return
		}
	}
	_ = zw.Close()
}

func (s *Server) deleteRecording(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	if s.recorder.Active(rec.RoomID) == rec.ID {
		httpError(w, http.StatusConflict, "stop the recording before deleting it")
		return
	}
	// Only ever remove a directory inside the recordings dir.
	rel, err := filepath.Rel(s.recordingsDir, rec.Dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || strings.ContainsRune(rel, filepath.Separator) {
		httpError(w, http.StatusInternalServerError, "recording directory is outside the recordings dir")
		return
	}
	if err := os.RemoveAll(rec.Dir); err != nil {
		serverError(w, err)
		return
	}
	if err := s.store.DeleteRecording(rec.ID); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- recording viewer and share links ---

type viewTrack struct {
	URL                 string `json:"url"`
	ParticipantIdentity string `json:"participant_identity"`
	ParticipantName     string `json:"participant_name"`
	Kind                string `json:"kind"`
	Source              string `json:"source"`
	OffsetMs            int64  `json:"offset_ms"`
	DurationMs          int64  `json:"duration_ms"`
	Width               int    `json:"width,omitempty"`
	Height              int    `json:"height,omitempty"`
}

type viewResponse struct {
	RoomName    string      `json:"room_name"`
	StartedAt   time.Time   `json:"started_at"`
	DurationMs  int64       `json:"duration_ms"`
	Tracks      []viewTrack `json:"tracks"`
	Chat        []viewChat  `json:"chat"`
	DownloadURL string      `json:"download_url,omitempty"`
}

type viewChat struct {
	OffsetMs int64  `json:"offset_ms"`
	Name     string `json:"name"`
	Text     string `json:"text"`
}

// buildView lists a finished recording's playable tracks, with file URLs under fileBase.
func buildView(w http.ResponseWriter, rec *store.Recording, fileBase string) (*viewResponse, bool) {
	if rec.EndedAt == nil {
		httpError(w, http.StatusConflict, "this recording is still in progress")
		return nil, false
	}
	m, err := recorder.ReadManifest(rec.Dir)
	if err != nil {
		httpError(w, http.StatusNotFound, "this recording's files are missing")
		return nil, false
	}
	v := &viewResponse{RoomName: rec.RoomName, StartedAt: rec.StartedAt, Tracks: []viewTrack{}}
	v.Chat = []viewChat{}
	for _, c := range recorder.ReadChat(rec.Dir) {
		v.Chat = append(v.Chat, viewChat{OffsetMs: c.OffsetMs, Name: c.ParticipantName, Text: c.Text})
	}
	for _, t := range m.Tracks {
		if t.Error != "" || t.DurationMs <= 0 {
			continue
		}
		if _, err := os.Stat(filepath.Join(rec.Dir, t.File)); err != nil {
			continue
		}
		v.Tracks = append(v.Tracks, viewTrack{
			URL:                 fileBase + url.PathEscape(t.File),
			ParticipantIdentity: t.ParticipantIdentity,
			ParticipantName:     t.ParticipantName,
			Kind:                t.Kind,
			Source:              t.Source,
			OffsetMs:            t.StartOffsetMs,
			DurationMs:          t.DurationMs,
			Width:               t.Width,
			Height:              t.Height,
		})
		v.DurationMs = max(v.DurationMs, t.StartOffsetMs+t.DurationMs)
	}
	return v, true
}

func (s *Server) ownerView(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	v, ok := buildView(w, rec, "/recordings/"+rec.ID+"/files/")
	if !ok {
		return
	}
	v.DownloadURL = "/recordings/" + rec.ID + "/archive.zip"
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) loadShared(w http.ResponseWriter, r *http.Request) (*store.Recording, bool) {
	rec, err := s.store.GetRecordingByShareSecret(r.PathValue("secret"))
	if errors.Is(err, store.ErrNotFound) {
		httpError(w, http.StatusNotFound, "this link is not valid")
		return nil, false
	}
	if err != nil {
		serverError(w, err)
		return nil, false
	}
	return rec, true
}

func (s *Server) sharedView(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadShared(w, r)
	if !ok {
		return
	}
	if v, ok := buildView(w, rec, "/r/"+url.PathEscape(rec.ShareSecret)+"/files/"); ok {
		writeJSON(w, http.StatusOK, v)
	}
}

// sharedFile serves a shared recording's media files only (not manifest.json or chat.json, which hold participant
// identities; the shared view already carries display names and chat).
func (s *Server) sharedFile(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadShared(w, r)
	if !ok {
		return
	}
	name := r.PathValue("file")
	for _, f := range recordingFiles(rec) {
		if f == name && strings.HasSuffix(f, ".webm") {
			w.Header().Set("Cache-Control", "private, max-age=3600")
			http.ServeFile(w, r, filepath.Join(rec.Dir, f))
			return
		}
	}
	httpError(w, http.StatusNotFound, "no such file")
}

func (s *Server) shareRecording(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	rec, err := s.store.ShareRecording(rec.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"share_secret": rec.ShareSecret})
}

func (s *Server) unshareRecording(w http.ResponseWriter, r *http.Request) {
	rec, ok := s.loadRecording(w, r)
	if !ok {
		return
	}
	if err := s.store.UnshareRecording(rec.ID); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func serverError(w http.ResponseWriter, err error) {
	slog.Error("request failed", "err", err)
	httpError(w, http.StatusInternalServerError, "internal error")
}
