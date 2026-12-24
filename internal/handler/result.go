package handler

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/garv2003/code-execution-engine/internal/pushsub"
)

type ResultHandler struct {
	redisClient *pushsub.RedisClient
}

func NewResultHandler(rc *pushsub.RedisClient) ResultHandler {
	return ResultHandler{redisClient: rc}
}

func (rh *ResultHandler) Result(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "Missing job ID", http.StatusBadRequest)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Subscribe before looking for a finished result. The other way round, a
	// job finishing in between is missed and the client waits forever.
	pubsub := rh.redisClient.SubscribeResult(r.Context(), id)
	defer pubsub.Close()
	if _, err := pubsub.Receive(r.Context()); err != nil {
		slog.Error("Failed subscribing to result", "job_id", id, "error", err)
		http.Error(w, "Failed fetching result", http.StatusInternalServerError)
		return
	}

	cachedResult, found, err := rh.redisClient.GetResult(r.Context(), id)
	if err != nil {
		slog.Error("Failed fetching cached result", "job_id", id, "error", err)
		http.Error(w, "Failed fetching result", http.StatusInternalServerError)
		return
	}
	if !found {
		if _, exists, err := rh.redisClient.GetJobRecord(r.Context(), id); err == nil && !exists {
			http.Error(w, "Job not found", http.StatusNotFound)
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	// A queued job can outlast the server's write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	if found {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", cachedResult)
		flusher.Flush()
		return
	}

	_, _ = fmt.Fprintf(w, "data: {\"status\":\"subscribed\",\"id\":%q}\n\n", id)
	flusher.Flush()

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	ch := pubsub.Channel()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepAlive.C:
			if _, err := fmt.Fprint(w, ": waiting\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case msg, ok := <-ch:
			if !ok {
				slog.Warn("Redis pubsub channel closed unexpectedly", "job_id", id)
				return
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", msg.Payload)
			flusher.Flush()
			return
		}
	}
}
