package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"

	"github.com/cloud-in-a-bottle/huddle/internal/store"
)

// Chat goes through the server rather than peer to peer, so it can be kept: people who join late (or reload) get the
// call's history, and a recording includes the chat sent while it ran. The server stores each message and relays it
// to the room as a LiveKit data packet on ChatTopic. A room's chat is deleted when its call ends.

// ChatTopic is the data-packet topic chat messages are relayed on.
const ChatTopic = "huddle.chat"

const (
	chatTokenHeader = "X-Huddle-Chat-Token"
	chatPurpose     = "huddle.chat"
	maxChatRunes    = 2000
	// Per participant: at most chatBurst messages per chatWindow.
	chatBurst  = 20
	chatWindow = 10 * time.Second
)

// chatToken issues the credential a participant uses for chat. It is a LiveKit-signed JWT that cannot join a room
// (no RoomJoin grant), and it outlives the 2-hour join token, which the browser cannot read once LiveKit refreshes it.
func (s *Server) chatToken(roomID, identity, name string) (string, error) {
	return auth.NewAccessToken(s.apiKey, s.apiSecret).
		SetVideoGrant(&auth.VideoGrant{Room: roomID}).
		SetIdentity(identity).
		SetName(name).
		SetAttributes(map[string]string{"purpose": chatPurpose}).
		SetValidFor(24 * time.Hour).
		ToJWT()
}

type chatSender struct {
	roomID, identity, name string
}

func (s *Server) verifyChatToken(r *http.Request) (*chatSender, error) {
	raw := r.Header.Get(chatTokenHeader)
	if raw == "" {
		return nil, errors.New("missing chat token")
	}
	v, err := auth.ParseAPIToken(raw)
	if err != nil || v.APIKey() != s.apiKey {
		return nil, errors.New("invalid chat token")
	}
	_, grants, err := v.Verify(s.apiSecret)
	if err != nil {
		return nil, err
	}
	if grants.Attributes["purpose"] != chatPurpose || grants.Video == nil || grants.Video.Room == "" || grants.Video.RoomJoin {
		return nil, errors.New("not a chat token")
	}
	return &chatSender{roomID: grants.Video.Room, identity: grants.Identity, name: grants.Name}, nil
}

func (s *Server) chatHistory(w http.ResponseWriter, r *http.Request) {
	sender, err := s.verifyChatToken(r)
	if err != nil {
		httpError(w, http.StatusUnauthorized, err.Error())
		return
	}
	msgs, err := s.store.ListChat(sender.roomID, time.Time{}, time.Time{})
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, msgs)
}

func (s *Server) chatSend(w http.ResponseWriter, r *http.Request) {
	sender, err := s.verifyChatToken(r)
	if err != nil {
		httpError(w, http.StatusUnauthorized, err.Error())
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid request")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" || utf8.RuneCountInString(text) > maxChatRunes {
		httpError(w, http.StatusBadRequest, "messages must be 1 to 2000 characters")
		return
	}
	if _, err := s.store.GetRoom(sender.roomID); err != nil {
		httpError(w, http.StatusGone, "this room no longer exists")
		return
	}
	if !s.chatLimiter.allow(sender.identity) {
		httpError(w, http.StatusTooManyRequests, "slow down a little")
		return
	}
	msg := &store.ChatMessage{RoomID: sender.roomID, Identity: sender.identity, Name: sender.name, Text: text}
	if err := s.store.AddChat(msg); err != nil {
		serverError(w, err)
		return
	}
	payload, _ := json.Marshal(msg)
	topic := ChatTopic
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.roomClient.SendData(ctx, &livekit.SendDataRequest{
		Room: sender.roomID, Data: payload, Kind: livekit.DataPacket_RELIABLE, Topic: &topic,
	}); err != nil {
		// Stored but not relayed live; others still see it in history.
		slog.Warn("relaying chat message", "room", sender.roomID, "err", err)
	}
	writeJSON(w, http.StatusOK, msg)
}

type rateLimiter struct {
	mu   sync.Mutex
	sent map[string][]time.Time
}

func (l *rateLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent == nil {
		l.sent = map[string][]time.Time{}
	}
	now := time.Now()
	recent := l.sent[key][:0]
	for _, t := range l.sent[key] {
		if now.Sub(t) < chatWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= chatBurst {
		l.sent[key] = recent
		return false
	}
	l.sent[key] = append(recent, now)
	// Drop idle keys so the map does not grow without bound.
	if len(l.sent) > 10000 {
		for k, ts := range l.sent {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) > chatWindow {
				delete(l.sent, k)
			}
		}
	}
	return true
}
