package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Sskadii1/haise/internal/domain"
)

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	var afterSeq int64
	if raw := strings.TrimSpace(r.Header.Get("Last-Event-ID")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed >= 0 {
			afterSeq = parsed
		}
	} else if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed >= 0 {
			afterSeq = parsed
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Subscribe BEFORE querying historical events to avoid gaps between replay and live stream.
	liveCh, unsub := s.engine.Store().SubscribeEvents()
	defer unsub()

	lastSent := afterSeq
	backlog, err := s.engine.Store().ListEventsAfter(r.Context(), afterSeq, 500)
	if err == nil {
		for _, ev := range backlog {
			if err := s.writeSSEEvent(w, ev); err != nil {
				return
			}
			if ev.Seq > lastSent {
				lastSent = ev.Seq
			}
		}
		flusher.Flush()
	}

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev, ok := <-liveCh:
			if !ok {
				return
			}
			if ev.Seq <= lastSent {
				continue
			}
			if err := s.writeSSEEvent(w, ev); err != nil {
				return
			}
			lastSent = ev.Seq
			flusher.Flush()
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) writeSSEEvent(w http.ResponseWriter, ev domain.Event) error {
	ev.PayloadJSON = s.redact(ev.PayloadJSON)
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, string(data))
	return err
}
