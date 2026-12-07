package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"portexa/internal/accounts"
)

const (
	defaultSSEHeartbeatInterval = 15 * time.Second
	defaultSSERetryMS           = 3000
)

func parsePositionFilter(r *http.Request) (accounts.PositionFilter, bool) {
	query := r.URL.Query()
	for key, values := range query {
		if len(values) != 1 || (key != "symbol" && key != "side" && key != "loss_only") {
			return accounts.PositionFilter{}, false
		}
	}
	if query.Has("loss_only") && query.Get("loss_only") != "true" && query.Get("loss_only") != "false" {
		return accounts.PositionFilter{}, false
	}
	return accounts.PositionFilter{
		Side:     query.Get("side"),
		Symbol:   query.Get("symbol"),
		LossOnly: query.Get("loss_only") == "true",
	}, true
}

func (s *Server) livePositions(w http.ResponseWriter, r *http.Request) {
	filter, ok := parsePositionFilter(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不支持此查询参数"})
		return
	}
	view, err := s.accounts.LivePositions(r.Context(), r.PathValue("id"), filter, r.Method == http.MethodPost)
	if err != nil {
		fail(w, err)
		return
	}
	if r.Method == http.MethodPost && view.SyncState == "queued" {
		s.scheduler.Wake()
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) livePositionsStream(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" && origin != s.config.Origin {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "请求来源无效"})
		return
	}
	filter, ok := parsePositionFilter(r)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "不支持此查询参数"})
		return
	}
	accountID := r.PathValue("id")
	initial, err := s.accounts.LivePositions(r.Context(), accountID, filter, false)
	if err != nil {
		fail(w, err)
		return
	}
	if initial.StreamMode == "" {
		initial.StreamMode = accounts.DeriveStreamMode(initial.SyncEnabled, initial.MarketRest, initial.SyncState == "failed")
	}
	if initial.SyncEnabled && !initial.MarketRest && initial.CadenceMS == 0 {
		initial.CadenceMS = accounts.DefaultLiveCadence.Milliseconds()
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch, unsubscribe := s.accounts.LiveHub().Subscribe(accountID)
	defer unsubscribe()
	s.scheduler.Wake()

	if _, err := fmt.Fprintf(w, "retry: %d\n\n", defaultSSERetryMS); err != nil {
		return
	}
	initSeq := uint64(0)
	if latest, exists := s.accounts.LiveHub().Latest(accountID); exists {
		initSeq = latest.Seq
	}
	if err := writeSSEEvent(w, strconv.FormatUint(initSeq, 10), "positions", initial); err != nil {
		return
	}
	_ = rc.Flush()

	heartbeatInterval := s.config.StreamHeartbeatInterval
	if heartbeatInterval <= 0 {
		heartbeatInterval = defaultSSEHeartbeatInterval
	}
	heartbeat := time.NewTicker(heartbeatInterval)
	defer heartbeat.Stop()

	currentMode := initial.StreamMode
	for {
		select {
		case <-r.Context().Done():
			return
		case ev, open := <-ch:
			if !open {
				return
			}
			switch ev.Kind {
			case "positions":
				if ev.State == nil {
					continue
				}
				payload := accounts.ProjectLivePositions(*ev.State, filter, s.accounts.Now())
				if payload.StreamMode != "" {
					currentMode = payload.StreamMode
				}
				if err := writeSSEEvent(w, strconv.FormatUint(ev.Seq, 10), "positions", payload); err != nil {
					return
				}
				_ = rc.Flush()
			case "status":
				if ev.Status == nil {
					continue
				}
				if ev.Status.StreamMode != "" {
					currentMode = ev.Status.StreamMode
				}
				if err := writeSSEEvent(w, strconv.FormatUint(ev.Seq, 10), "status", ev.Status); err != nil {
					return
				}
				_ = rc.Flush()
			case "stream_error":
				if ev.StreamError != nil {
					_ = writeSSEEvent(w, "", "stream_error", ev.StreamError)
					_ = rc.Flush()
				}
				return
			}
		case <-heartbeat.C:
			beat := struct {
				TS         int64  `json:"ts"`
				StreamMode string `json:"stream_mode"`
			}{
				TS:         s.accounts.Now().UnixMilli(),
				StreamMode: currentMode,
			}
			if err := writeSSEEvent(w, "", "heartbeat", beat); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}

func writeSSEEvent(w http.ResponseWriter, id, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if id != "" {
		if _, err := fmt.Fprintf(w, "id: %s\n", id); err != nil {
			return err
		}
	}
	if event != "" {
		if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}
